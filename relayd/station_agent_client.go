//go:build windows || linux

package main

// HTTP client for the Station daemon API, shared by the Windows (TCP + token)
// and Linux (Unix socket) agents. Lifecycle — finding or starting the daemon
// — lives in station_agent_windows.go and station_agent_linux.go.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// stationAgent is the per-relayd-process client of the Station daemon. On
// Windows it dials the WSL2 daemon over TCP with a bearer token; on Linux it
// uses the daemon's Unix socket, protected by file permissions.
type stationAgent struct {
	distro string // Windows: WSL2 distro hosting the daemon
	port   int    // Windows: daemon TCP port
	base   string // URL prefix, e.g. http://127.0.0.1:1234 or http://station
	http   *http.Client

	tokMu sync.RWMutex
	token string

	storageWarning atomic.Pointer[string] // last reported by /health
	outdated       atomic.Bool            // lacks a feature of this release
}

func (a *stationAgent) setToken(t string) {
	a.tokMu.Lock()
	a.token = t
	a.tokMu.Unlock()
}

func (a *stationAgent) getToken() string {
	a.tokMu.RLock()
	defer a.tokMu.RUnlock()
	return a.token
}

// authTransport adds the bearer token and retries once with a re-read token
// when the daemon was restarted with a new one.
type authTransport struct {
	a    *stationAgent
	next http.RoundTripper
}

func (t *authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tok := t.a.getToken()
	r := req
	if tok != "" {
		r = req.Clone(req.Context())
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := t.next.RoundTrip(r)
	if err != nil || resp.StatusCode != http.StatusUnauthorized || req.Body != nil && req.GetBody == nil {
		return resp, err
	}
	resp.Body.Close()
	t.a.refreshToken()
	r2 := req.Clone(req.Context())
	if req.GetBody != nil {
		if r2.Body, err = req.GetBody(); err != nil {
			return nil, err
		}
	}
	if tok := t.a.getToken(); tok != "" {
		r2.Header.Set("Authorization", "Bearer "+tok)
	}
	return t.next.RoundTrip(r2)
}

func newAgentHTTPClient(a *stationAgent, tr http.RoundTripper) *http.Client {
	return &http.Client{Timeout: 0, Transport: &authTransport{a: a, next: tr}}
}

const (
	stationAgentProbeTO = 2 * time.Second

	agentContentType = "Content-Type"
	agentMIMEJSON    = "application/json"
	agentSnapshotPfx = "/snapshot/"
)

// healthy sends GET /health to the daemon and returns true on 200 OK.
func (a *stationAgent) healthy() bool {
	if a.base == "" || a.http == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), stationAgentProbeTO)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, a.url("/health"), nil)
	resp, err := a.http.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var health struct {
		StorageWarning string   `json:"storage_warning"`
		Features       []string `json:"features"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&health) == nil {
		a.outdated.Store(!slices.Contains(health.Features, "egress-forward"))
		if old := a.storageWarning.Swap(&health.StorageWarning); health.StorageWarning != "" && (old == nil || *old != health.StorageWarning) {
			fmt.Fprintf(os.Stderr, "station storage: %s\n", health.StorageWarning)
		}
	}
	return true
}

// volume checks for (GET) or deletes (DELETE) a named volume and reports
// whether it existed. Daemons from before volume support return an error.
func (a *stationAgent) volume(method, name string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, a.url("/volume/"+url.PathEscape(name)), nil)
	if err != nil {
		return false, err
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	text := strings.TrimSpace(string(body))
	switch {
	case resp.StatusCode == http.StatusNoContent:
		return true, nil
	case resp.StatusCode == http.StatusNotFound && text == "volume not found":
		return false, nil
	case resp.StatusCode == http.StatusNotFound:
		return false, errStationVolumesUnsupported
	}
	return false, fmt.Errorf("volume %s: %s", name, text)
}

var errStationVolumesUnsupported = errors.New("the running Station daemon is too old to report volumes; restart it")

func (a *stationAgent) url(path string) string {
	return a.base + path
}

// agentProxyStartResp is the response from POST /proxy/start.
// Defined here rather than in vessel_agent_types.go because it is only
// consumed by the Windows agent implementation.
type agentProxyStartResp struct {
	Port int `json:"port"`
	PID  int `json:"pid"`
}

// ─── build ────────────────────────────────────────────────────────────────────

type agentBuildReq struct {
	Dockerfile   string `json:"dockerfile"`
	ContextDir   string `json:"context_dir"`
	SnapshotName string `json:"snapshot_name"`
}

// BuildDockerfile delegates a Dockerfile build to the WSL2 daemon.  Log lines
// are streamed to logw as they arrive; the manifest is returned on success.
// The daemon saves the snapshot in WSL2-native storage (ext4) — no Windows-side
// rootfs copy or manifest stub is needed.
// callerCtx is combined with an internal build timeout so HTTP client
// disconnects cancel the in-progress build.
func (a *stationAgent) BuildDockerfile(callerCtx context.Context, dockerfile, contextDir, snapshotName string, logw io.Writer) (*stationManifest, error) {
	body, _ := json.Marshal(agentBuildReq{
		Dockerfile:   toWSLPath(dockerfile),
		ContextDir:   toWSLPath(contextDir),
		SnapshotName: snapshotName,
	})
	timeoutCtx, cancel := context.WithTimeout(callerCtx, stationAgentBuildTimeout())
	defer cancel()
	ctx := timeoutCtx
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.url("/build-dockerfile"), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set(agentContentType, agentMIMEJSON)
	longClient := &http.Client{Transport: a.http.Transport}
	resp, err := longClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("vessel agent build: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("vessel agent build: status %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	return readBuildStream(resp.Body, logw, stationAgentBuildIdleTimeout())
}

func stationAgentBuildTimeout() time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(os.Getenv("RELAY_STATION_AGENT_BUILD_TIMEOUT_SECONDS")))
	if err != nil || secs <= 0 {
		secs = 600
	}
	return time.Duration(secs) * time.Second
}

func stationAgentBuildIdleTimeout() time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(os.Getenv("RELAY_STATION_AGENT_BUILD_IDLE_TIMEOUT_SECONDS")))
	if err != nil || secs <= 0 {
		secs = 45
	}
	return time.Duration(secs) * time.Second
}

// readBuildStream reads the L:/M:/E: line protocol from the daemon build
// response, forwarding log lines to logw and returning the manifest on success.
func readBuildStream(body io.Reader, logw io.Writer, idleTimeout time.Duration) (*stationManifest, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 1<<20), 1<<20)
	type streamEvent struct {
		line string
		err  error
	}
	events := make(chan streamEvent, 16)
	go func() {
		for scanner.Scan() {
			events <- streamEvent{line: scanner.Text()}
		}
		if err := scanner.Err(); err != nil {
			events <- streamEvent{err: fmt.Errorf("read build stream: %w", err)}
		} else {
			events <- streamEvent{err: io.EOF}
		}
		close(events)
	}()

	timer := time.NewTimer(idleTimeout)
	defer timer.Stop()
	resetTimer := func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(idleTimeout)
	}

	for {
		select {
		case ev, ok := <-events:
			if !ok {
				return nil, fmt.Errorf("vessel agent build: stream ended without result")
			}
			resetTimer()
			if ev.err != nil {
				if ev.err == io.EOF {
					return nil, fmt.Errorf("vessel agent build: stream ended without result")
				}
				return nil, ev.err
			}
			line := ev.line
			switch {
			case strings.HasPrefix(line, "L:"):
				if logw != nil {
					_, _ = fmt.Fprintln(logw, line[2:])
				}
			case strings.HasPrefix(line, "M:"):
				var m stationManifest
				if err := json.Unmarshal([]byte(line[2:]), &m); err != nil {
					return nil, fmt.Errorf("decode build manifest: %w", err)
				}
				if m.Env == nil {
					m.Env = map[string]string{}
				}
				return &m, nil
			case strings.HasPrefix(line, "E:"):
				return nil, fmt.Errorf("%s", line[2:])
			}
		case <-timer.C:
			return nil, fmt.Errorf("vessel agent build: stream idle for %s", idleTimeout)
		}
	}
}

// ─── snapshot operations ──────────────────────────────────────────────────────

// GetManifest returns the manifest for a snapshot stored in WSL2.
func (a *stationAgent) GetManifest(snapshotName string) (*stationManifest, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet,
		a.url(agentSnapshotPfx+snapshotName+"/manifest"), nil)
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("snapshot %q not found in WSL2", snapshotName)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("get manifest: HTTP %d", resp.StatusCode)
	}
	var m stationManifest
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		return nil, err
	}
	if m.Env == nil {
		m.Env = map[string]string{}
	}
	return &m, nil
}

// SnapshotExists returns true when the named snapshot is present in WSL2.
func (a *stationAgent) SnapshotExists(name string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, a.url(agentSnapshotPfx+name), nil)
	resp, err := a.http.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// DeleteSnapshot removes a WSL2-native snapshot by name.
func (a *stationAgent) DeleteSnapshot(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodDelete, a.url(agentSnapshotPfx+name), nil)
	resp, err := a.http.Do(req)
	if err == nil {
		resp.Body.Close()
	}
}

type agentPruneReq struct {
	Prefix string   `json:"prefix"`
	Keep   []string `json:"keep"`
}

// PruneSnapshots removes WSL2-side snapshots matching prefix, preserving those
// in keep.  Best-effort — failures are silently ignored.
func (a *stationAgent) PruneSnapshots(prefix string, keep []string) {
	body, _ := json.Marshal(agentPruneReq{Prefix: prefix, Keep: keep})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost,
		a.url("/snapshots/prune"), bytes.NewReader(body))
	req.Header.Set(agentContentType, agentMIMEJSON)
	resp, err := a.http.Do(req)
	if err == nil {
		resp.Body.Close()
	}
}

// ─── container run / stop ────────────────────────────────────────────────────

// RunContainer starts a container from a snapshot image inside WSL2.
// Returns the container record on success.
func (a *stationAgent) RunContainer(req agentRunContainerReq) (*agentRunContainerResp, error) {
	body, _ := json.Marshal(req)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	httpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost,
		a.url("/container/run"), bytes.NewReader(body))
	httpReq.Header.Set(agentContentType, agentMIMEJSON)
	resp, err := a.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("vessel agent run container: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("vessel agent run container: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var result agentRunContainerResp
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode run container response: %w", err)
	}
	return &result, nil
}

// StopApp stops all containers and the edge proxy for an app inside WSL2.
func (a *stationAgent) StopApp(name string) bool {
	body, _ := json.Marshal(struct {
		App string `json:"app"`
	}{App: name})
	// Longer than the longest stop grace Relay requests (databases).
	ctx, cancel := context.WithTimeout(context.Background(), stationDatabaseStopGrace+15*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost,
		a.url("/container/stop"), bytes.NewReader(body))
	req.Header.Set(agentContentType, agentMIMEJSON)
	resp, err := a.http.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// ─── proxy ────────────────────────────────────────────────────────────────────

// ProxyStart starts (or recreates) the edge proxy for an app inside WSL2.
// Returns the proxy listen port on success.
func (a *stationAgent) ProxyStart(req agentProxyReq) (int, error) {
	body, _ := json.Marshal(req)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	httpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost,
		a.url("/proxy/start"), bytes.NewReader(body))
	httpReq.Header.Set(agentContentType, agentMIMEJSON)
	resp, err := a.http.Do(httpReq)
	if err != nil {
		return 0, fmt.Errorf("vessel agent proxy start: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(resp.Body)
		return 0, fmt.Errorf("vessel agent proxy start: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var result agentProxyStartResp
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return 0, fmt.Errorf("decode proxy start response: %w", err)
	}
	return result.Port, nil
}

// ProxySwap hot-swaps the upstream(s) on a running proxy inside WSL2.
func (a *stationAgent) ProxySwap(req agentProxyReq) error {
	body, _ := json.Marshal(req)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	httpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost,
		a.url("/proxy/swap"), bytes.NewReader(body))
	httpReq.Header.Set(agentContentType, agentMIMEJSON)
	resp, err := a.http.Do(httpReq)
	if err != nil {
		return fmt.Errorf("vessel agent proxy swap: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(resp.Body)
		if resp.StatusCode == http.StatusConflict && resp.Header.Get("X-Station-Proxy") == "legacy" {
			return errAgentLegacyProxy
		}
		return fmt.Errorf("vessel agent proxy swap: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

// ProxyStop stops the edge proxy for an app inside WSL2.
func (a *stationAgent) ProxyStop(name string) {
	body, _ := json.Marshal(struct {
		App string `json:"app"`
	}{App: name})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost,
		a.url("/proxy/stop"), bytes.NewReader(body))
	req.Header.Set(agentContentType, agentMIMEJSON)
	if resp, err := a.http.Do(req); err == nil {
		resp.Body.Close()
	}
}

// WaitReady asks the daemon to probe the container from next to it and
// return as soon as it answers (or exits). One round trip replaces relayd's
// polling loop with exponential backoff.
func (a *stationAgent) WaitReady(id, path string, strict bool, timeout time.Duration) (*agentWaitReadyResp, error) {
	body, _ := json.Marshal(agentWaitReadyReq{ID: id, Path: path, Strict: strict, TimeoutMS: int(timeout / time.Millisecond)})
	ctx, cancel := context.WithTimeout(context.Background(), timeout+5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, a.url("/container/wait-ready"), bytes.NewReader(body))
	req.Header.Set(agentContentType, agentMIMEJSON)
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return nil, errAgentUnsupported // older daemon
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("station wait-ready: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out agentWaitReadyResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Stats returns daemon and per-container resource accounting.
func (a *stationAgent) Stats() (*agentStatsResp, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, a.url("/stats"), nil)
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("station stats: HTTP %d", resp.StatusCode)
	}
	var out agentStatsResp
	return &out, json.NewDecoder(resp.Body).Decode(&out)
}

func daemonContainerRunning(id string, probe bool, path string) bool {
	a, err := getStationAgent()
	if err != nil || a == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), stationAgentProbeTO)
	defer cancel()
	query := url.Values{"id": {id}}
	if probe {
		query.Set("probe", "http")
		query.Set("path", path)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, a.url("/container/running?"+query.Encode()), nil)
	if err != nil {
		return false
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusNoContent
}

func daemonProxyPort(app string) int {
	a, err := getStationAgent()
	if err != nil || a == nil {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), stationAgentProbeTO)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, a.url("/proxy/running?app="+url.QueryEscape(app)), nil)
	if err != nil {
		return 0
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return 0
	}
	port, _ := strconv.Atoi(resp.Header.Get("X-Station-Port"))
	return port
}

func (a *stationAgent) routePoolsSupported() bool {
	ctx, cancel := context.WithTimeout(context.Background(), stationAgentProbeTO)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.url("/health"), nil)
	if err != nil {
		return false
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var status struct {
		Features []string `json:"features"`
	}
	if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&status) != nil {
		return false
	}
	for _, f := range status.Features {
		if f == "route-pools-v1" {
			return true
		}
	}
	return false
}
