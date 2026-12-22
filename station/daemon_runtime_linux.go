//go:build linux

package main

// Daemon-side container lifecycle: supervision, readiness, stop, statistics
// and restart reconciliation.
//
// Containers started by the daemon are supervised in-process through their
// pidfd (one goroutine each, blocked in waitid; no polling and no extra
// supervisor process per container). Containers are separate processes in
// their own namespaces, so they keep running if the daemon crashes; on
// start-up the daemon re-adopts them via pidfd_open, so healthy workloads are
// never restarted just because the daemon restarted.

import (
	"bufio"
	"context"
	crand "crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

type managed struct {
	mu       sync.Mutex
	rec      *ContainerRecord
	pidfd    int
	exited   chan struct{} // closed when the current process exits
	stopping bool
	// spawnMu is held while a restart creates kernel resources. A stop waits
	// for it, so its cleanup always sees everything the restart created.
	spawnMu sync.Mutex
}

var registry = struct {
	sync.RWMutex
	byID map[string]*managed
}{byID: map[string]*managed{}}

func registryGet(id string) *managed {
	registry.RLock()
	defer registry.RUnlock()
	return registry.byID[id]
}

// adopt starts supervising a running process. For children started by this
// daemon, wait reaps via cmd.Wait; for re-adopted orphans the pidfd is polled.
func adopt(rec *ContainerRecord, pidfd int, wait func() (int, error)) *managed {
	m := &managed{rec: rec, pidfd: pidfd, exited: make(chan struct{})}
	registry.Lock()
	registry.byID[rec.ID] = m
	registry.Unlock()
	go m.supervise(wait)
	return m
}

func (m *managed) supervise(wait func() (int, error)) {
	backoff := time.Duration(0)
	for {
		code, _ := wait()
		m.mu.Lock()
		now := time.Now()
		m.rec.ExitCode = &code
		m.rec.Exited = &now
		// Capture OOM kills before the cgroup can be removed.
		if m.rec.Cgroup {
			if st, err := cgroupReadStats(m.rec.ID); err == nil && st.OOMKills > 0 {
				m.rec.OOMKills += st.OOMKills
			}
		}
		if m.pidfd >= 0 {
			unix.Close(m.pidfd)
			m.pidfd = -1
		}
		close(m.exited)
		stopping := m.stopping
		policy := m.rec.RestartPolicy
		uptime := now.Sub(m.rec.Started)
		m.mu.Unlock()
		if m.rec.OOMKills > 0 && !stopping {
			daemonLog("container %s (%s) was OOM-killed (memory limit %d bytes)", m.rec.ID, m.rec.App, m.rec.Limits.MemoryBytes)
		}

		if stopping || !shouldRestart(policy, code) {
			if !stopping {
				_ = saveRecord(m.rec)
				// Free resources of a crashed, non-restarting container; keep
				// the record and logs for inspection.
				if m.rec.Cgroup {
					_ = cgroupKill(m.rec.ID, 2*time.Second)
				}
				teardownContainerNetwork(m.rec)
			}
			return
		}
		if uptime > 10*time.Second {
			backoff = 0 // it ran healthily; restart immediately
		}
		// Respawn with exponential backoff until it starts or is stopped.
		for {
			if backoff == 0 {
				backoff = 100 * time.Millisecond
			} else {
				backoff = min(backoff*2, 30*time.Second)
			}
			daemonLog("container %s (%s) exited with %d; restarting in %s", m.rec.ID, m.rec.App, code, backoff)
			time.Sleep(backoff)
			m.spawnMu.Lock()
			m.mu.Lock()
			stop := m.stopping
			rec := m.rec
			m.mu.Unlock()
			if stop {
				m.spawnMu.Unlock()
				return
			}
			if rec.Cgroup {
				_ = cgroupKill(rec.ID, 2*time.Second) // no stragglers from the old run
			}
			pauseContainerNetwork(rec)
			lf, err := os.OpenFile(logPath(rec.ID), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
			if err != nil {
				m.spawnMu.Unlock()
				daemonLog("restart %s: open log: %v", rec.ID, err)
				continue
			}
			res, err := spawnContainer(rec, nil, lf, lf)
			lf.Close()
			if err != nil {
				m.spawnMu.Unlock()
				daemonLog("restart %s failed: %v", rec.ID, err)
				continue
			}
			m.mu.Lock()
			if m.stopping {
				m.mu.Unlock()
				_ = res.Cmd.Process.Kill()
				if res.PidFD >= 0 {
					unix.Close(res.PidFD)
				}
				_, _ = waitCmd(res.Cmd)
				m.spawnMu.Unlock()
				return
			}
			rec.PID = res.PID
			rec.Started = time.Now()
			rec.Restarts++
			rec.ExitCode, rec.Exited = nil, nil
			m.pidfd = res.PidFD
			m.exited = make(chan struct{})
			m.mu.Unlock()
			_ = saveRecord(rec)
			m.spawnMu.Unlock()
			cmd := res.Cmd
			wait = func() (int, error) { return waitCmd(cmd) }
			break
		}
	}
}

func shouldRestart(policy string, code int) bool {
	switch policy {
	case "always", "unless-stopped":
		return true
	case "on-failure":
		return code != 0
	}
	return false
}

// waitCmd reaps a child and returns its exit code (-1 when killed by a signal).
func waitCmd(cmd *exec.Cmd) (int, error) {
	err := cmd.Wait()
	if cmd.ProcessState != nil {
		return cmd.ProcessState.ExitCode(), err
	}
	return -1, err
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := crand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// pidfdWaiter waits for a process that is not our child (re-adopted after a
// daemon restart). Its exit status is unavailable; -1 is reported.
func pidfdWaiter(pfd int) func() (int, error) {
	return func() (int, error) {
		for !pidfdWait(pfd, time.Hour) {
		}
		return -1, nil
	}
}

// removeUnacknowledged deletes whatever a launch created under this ID. The
// record may hold nothing but the ID, so ownership is looked up by it.
func removeUnacknowledged(id string) {
	_ = cgroupKill(id, 5*time.Second)
	_ = withNetState(func(s *networkState) error {
		for key, r := range s.Containers {
			if r.Owner == id {
				delete(s.Containers, key)
			}
		}
		return nil
	})
	for _, dir := range []string{overlayBasePath(id), workdirPath(id), filepath.Join(runBaseDir(), "etc", id), containerDir(id)} {
		_ = os.RemoveAll(dir)
	}
}

// removeBlankRecords deletes container directories whose intent was never
// completely written. Nothing else exists for them. A directory with a log
// belongs to a CLI launch in progress.
func removeBlankRecords() {
	dirs, _ := filepath.Glob(filepath.Join(stateBaseDir(), "containers", "*"))
	for _, dir := range dirs {
		_, noConfig := os.Stat(filepath.Join(dir, "config.json"))
		_, noLog := os.Stat(filepath.Join(dir, "output.log"))
		if os.IsNotExist(noConfig) && os.IsNotExist(noLog) {
			_ = os.RemoveAll(dir)
		}
	}
}

// republish listens again on a container's published port, which the previous
// daemon process held.
func republish(rec *ContainerRecord) {
	if rec.PublishedPort <= 0 || rec.IP == "" {
		return
	}
	if _, err := publisher.acquire(net.JoinHostPort(rec.IP, strconv.Itoa(rec.Port)), rec.PublishedPort); err != nil {
		daemonLog("re-publish %s on %d: %v", rec.ID, rec.PublishedPort, err)
	}
}

// reconcileOnStart re-adopts live containers and cleans up after dead ones.
func reconcileOnStart() {
	removeBlankRecords()
	for _, rec := range allRecords() {
		if rec.Starting {
			// The caller never got an answer, so nobody will use or stop it.
			daemonLog("removing unacknowledged container %s (%s)", rec.ID, rec.App)
			removeUnacknowledged(rec.ID)
			continue
		}
		if rec.PID > 0 && pidAlive(rec.PID) && rec.ExitCode == nil && (!rec.Cgroup || slices.Contains(cgroupPIDs(rec.ID), rec.PID)) {
			pfd, err := unix.PidfdOpen(rec.PID, 0)
			if err != nil {
				continue
			}
			adopt(rec, pfd, pidfdWaiter(pfd))
			republish(rec)
			daemonLog("re-adopted container %s (%s) pid %d", rec.ID, rec.App, rec.PID)
			continue
		}
		if rec.ExitCode != nil {
			continue // already reported
		}
		if shouldRestart(rec.RestartPolicy, 1) {
			daemonLog("restarting container %s (%s) after daemon restart", rec.ID, rec.App)
			if rec.Cgroup {
				_ = cgroupKill(rec.ID, 2*time.Second)
			}
			lf, err := os.OpenFile(logPath(rec.ID), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
			if err != nil {
				continue
			}
			res, err := spawnContainer(rec, nil, lf, lf)
			lf.Close()
			if err != nil {
				daemonLog("restart %s failed: %v", rec.ID, err)
				continue
			}
			rec.PID, rec.Started = res.PID, time.Now()
			_ = saveRecord(rec)
			cmd := res.Cmd
			adopt(rec, res.PidFD, func() (int, error) { return waitCmd(cmd) })
			republish(rec)
			continue
		}
		code := -1
		now := time.Now()
		rec.ExitCode, rec.Exited = &code, &now
		_ = saveRecord(rec)
		if rec.Cgroup {
			_ = cgroupKill(rec.ID, 2*time.Second)
		}
		teardownContainerNetwork(rec)
	}
	for _, proxy := range allSlotRecords() {
		if !isProxyProcess(proxy) {
			// The host restarted, or the listener died with the daemon.
			daemonLog("restarting proxy %s", proxy.App)
			go relaunchProxy(proxy.App, proxy.PID)
			continue
		}
		superviseProxy(proxy.App, proxy.PID)
		if proxy.Journal != "" {
			if err := notifyProxy(proxy, time.Second); err != nil {
				daemonLog("route %s generation %d recovery unconfirmed: %v", proxy.App, proxy.Generation, err)
			}
		}
	}
	// A different state directory or a failed upgrade may still own these.
	// Only empty groups can safely be removed without a matching record.
	entries, _ := os.ReadDir(cgroupParent())
	for _, e := range entries {
		if e.IsDir() {
			if _, err := os.Stat(containerDir(e.Name())); os.IsNotExist(err) {
				if err := cgroupRemove(e.Name()); err != nil {
					daemonLog("unmatched cgroup %s retained: %v", e.Name(), err)
				}
			}
		}
	}
}

// stopManaged stops one container: SIGTERM, grace period, cgroup.kill, then
// releases network, rootfs and state.
func stopContainerRecord(rec *ContainerRecord) {
	trace := os.Getenv("STATION_TRACE") == "1"
	t0 := time.Now()
	step := func(name string) {
		if trace {
			daemonLog("stop %s: %-10s %8.3f ms", rec.ID, name, float64(time.Since(t0).Microseconds())/1000)
		}
	}
	grace := time.Duration(rec.StopGraceMS) * time.Millisecond
	if grace <= 0 {
		grace = 5 * time.Second
	}
	if rec.PublishedPort > 0 {
		publisher.release(rec.PublishedPort) // refuse new connections first
	}
	m := registryGet(rec.ID)
	if m != nil {
		m.mu.Lock()
		m.stopping = true
		exited := m.exited
		pfd := m.pidfd
		if pfd >= 0 {
			_ = unix.PidfdSendSignal(pfd, unix.SIGTERM, nil, 0)
		}
		m.mu.Unlock()
		select {
		case <-exited:
		case <-time.After(grace):
		}
		// From here on no restart is in progress and none will begin.
		m.spawnMu.Lock()
		defer m.spawnMu.Unlock()
	} else if rec.PID > 0 && pidAlive(rec.PID) {
		_ = terminatePID(rec.PID, grace)
	}
	step("term")
	if rec.Cgroup {
		_ = cgroupKill(rec.ID, 5*time.Second)
	} else if rec.PID > 0 && pidAlive(rec.PID) {
		_ = unix.Kill(rec.PID, unix.SIGKILL)
	}
	step("cgroup")
	if m != nil {
		<-m.exited
		registry.Lock()
		delete(registry.byID, rec.ID)
		registry.Unlock()
	}
	if rec.SupervisorPID > 0 && pidAlive(rec.SupervisorPID) {
		_ = terminatePID(rec.SupervisorPID, time.Second)
	}
	forgetContainerNetwork(rec)
	step("network")
	releaseImageRootfs(rec)
	step("rootfs")
	_ = os.RemoveAll(filepath.Join(runBaseDir(), "etc", rec.ID))
	_ = os.RemoveAll(containerDir(rec.ID))
	step("state")
}

// ─── readiness ────────────────────────────────────────────────────────────────

type waitReadyReq struct {
	ID        string `json:"id"`
	Path      string `json:"path,omitempty"`   // HTTP path; "" = TCP connect only
	Strict    bool   `json:"strict,omitempty"` // require 2xx (otherwise any HTTP response)
	TimeoutMS int    `json:"timeout_ms,omitempty"`
	Expect    string `json:"expect,omitempty"` // optional body substring
}

type waitReadyResp struct {
	Ready     bool    `json:"ready"`
	ElapsedUS float64 `json:"elapsed_us"`
	Probes    int     `json:"probes"`
	Status    int     `json:"status,omitempty"`
	Error     string  `json:"error,omitempty"`
	ExitCode  *int    `json:"exit_code,omitempty"`
	LogTail   string  `json:"log_tail,omitempty"`
}

// waitReady probes from inside the daemon, next to the container, so each
// probe costs a loopback/bridge round trip instead of a Windows↔WSL HTTP
// call. It returns as soon as the endpoint answers, or immediately if the
// process exits, instead of waiting out a timeout.
func waitReady(ctx context.Context, req waitReadyReq) waitReadyResp {
	t0 := time.Now()
	rec, err := loadRecord(req.ID)
	if err != nil {
		return waitReadyResp{Error: err.Error()}
	}
	host := rec.IP
	if host == "" {
		host = "127.0.0.1"
	}
	addr := net.JoinHostPort(host, strconv.Itoa(rec.Port))
	timeout := time.Duration(req.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	deadline := t0.Add(timeout)
	var exited <-chan struct{}
	if m := registryGet(req.ID); m != nil {
		m.mu.Lock()
		exited = m.exited
		m.mu.Unlock()
	}
	path := req.Path
	if path != "" && (!strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//")) {
		return waitReadyResp{Error: "invalid path"}
	}
	resp := waitReadyResp{}
	for {
		resp.Probes++
		status, ok := probeOnce(addr, path, req.Strict, req.Expect)
		resp.Status = status
		if ok {
			resp.Ready = true
			resp.ElapsedUS = float64(time.Since(t0).Nanoseconds()) / 1e3
			return resp
		}
		if exited != nil {
			select {
			case <-exited:
				resp.Error = "container exited before becoming ready"
				if m := registryGet(req.ID); m != nil {
					m.mu.Lock()
					resp.ExitCode = m.rec.ExitCode
					m.mu.Unlock()
				}
				resp.LogTail = tailFile(logPath(req.ID), 20)
				resp.ElapsedUS = float64(time.Since(t0).Nanoseconds()) / 1e3
				return resp
			default:
			}
		} else if !pidAlive(rec.PID) {
			resp.Error = "container is not running"
			resp.LogTail = tailFile(logPath(req.ID), 20)
			return resp
		}
		if time.Now().After(deadline) {
			resp.Error = fmt.Sprintf("not ready after %s", timeout)
			resp.ElapsedUS = float64(time.Since(t0).Nanoseconds()) / 1e3
			return resp
		}
		// Adaptive interval: dense while a fast app is likely to come up,
		// sparse for slow starters so probing costs no measurable CPU.
		el := time.Since(t0)
		delay := 250 * time.Microsecond
		switch {
		case el > 5*time.Second:
			delay = 20 * time.Millisecond
		case el > time.Second:
			delay = 5 * time.Millisecond
		case el > 100*time.Millisecond:
			delay = time.Millisecond
		}
		select {
		case <-ctx.Done():
			resp.Error = ctx.Err().Error()
			return resp
		case <-time.After(delay):
		}
	}
}

// probeOnce does a TCP connect and, when path is set, one HTTP/1.1 GET on the
// same connection. A refused connection costs ~20 µs.
func probeOnce(addr, path string, strict bool, expect string) (int, bool) {
	conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
	if err != nil {
		return 0, false
	}
	defer conn.Close()
	if path == "" {
		return 0, true
	}
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	host, _, _ := net.SplitHostPort(addr)
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: Relay-Readiness/1\r\nConnection: close\r\n\r\n", path, host); err != nil {
		return 0, false
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	if strict && resp.StatusCode/100 != 2 {
		return resp.StatusCode, false
	}
	if expect != "" {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		if !strings.Contains(string(b), expect) {
			return resp.StatusCode, false
		}
	}
	return resp.StatusCode, true
}

func tailFile(path string, lines int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, _ := f.Stat()
	off := st.Size() - 16384
	if off < 0 {
		off = 0
	}
	b := make([]byte, st.Size()-off)
	_, _ = f.ReadAt(b, off)
	parts := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(parts) > lines {
		parts = parts[len(parts)-lines:]
	}
	return strings.Join(parts, "\n")
}

// ─── statistics ───────────────────────────────────────────────────────────────

type containerStats struct {
	ID       string         `json:"id"`
	App      string         `json:"app"`
	PID      int            `json:"pid"`
	Running  bool           `json:"running"`
	Restarts int            `json:"restarts"`
	ExitCode *int           `json:"exit_code,omitempty"`
	Started  time.Time      `json:"started"`
	IP       string         `json:"ip,omitempty"`
	Port     int            `json:"port,omitempty"`
	Limits   ResourceLimits `json:"limits"`
	Cgroup   *CgroupStats   `json:"cgroup,omitempty"`
}

func collectStats(app string) []containerStats {
	var out []containerStats
	for _, rec := range allRecords() {
		if app != "" && rec.App != app {
			continue
		}
		cs := containerStats{ID: rec.ID, App: rec.App, PID: rec.PID, Running: pidAlive(rec.PID) && rec.ExitCode == nil,
			Restarts: rec.Restarts, ExitCode: rec.ExitCode, Started: rec.Started, IP: rec.IP, Port: rec.Port, Limits: rec.Limits}
		if m := registryGet(rec.ID); m != nil {
			m.mu.Lock()
			cs.Restarts, cs.ExitCode, cs.PID = m.rec.Restarts, m.rec.ExitCode, m.rec.PID
			m.mu.Unlock()
		}
		if rec.Cgroup {
			cs.Cgroup, _ = cgroupReadStats(rec.ID)
		}
		out = append(out, cs)
	}
	return out
}

type daemonSelfStats struct {
	PID        int     `json:"pid"`
	RSSBytes   int64   `json:"rss_bytes"`
	CPUSeconds float64 `json:"cpu_seconds"`
	Uptime     float64 `json:"uptime_seconds"`
	Containers int     `json:"containers"`
	Supervised int     `json:"supervised"`
	Version    string  `json:"version"`
}

var daemonStarted = time.Now()

func selfStats() daemonSelfStats {
	s := daemonSelfStats{PID: os.Getpid(), Uptime: time.Since(daemonStarted).Seconds(), Version: stationVersionLine()}
	if b, err := os.ReadFile("/proc/self/statm"); err == nil {
		f := strings.Fields(string(b))
		if len(f) > 1 {
			pages, _ := strconv.ParseInt(f[1], 10, 64)
			s.RSSBytes = pages * int64(os.Getpagesize())
		}
	}
	var ru unix.Rusage
	if unix.Getrusage(unix.RUSAGE_SELF, &ru) == nil {
		s.CPUSeconds = float64(ru.Utime.Nano()+ru.Stime.Nano()) / 1e9
	}
	registry.RLock()
	s.Supervised = len(registry.byID)
	registry.RUnlock()
	s.Containers = len(allRecords())
	return s
}

// ─── transport security ──────────────────────────────────────────────────────

// daemonToken protects the TCP listener. The Unix socket is protected by file
// permissions instead and needs no token.
var daemonToken string

func loadOrCreateToken(path string) (string, error) {
	if b, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(b))) >= 32 {
		return strings.TrimSpace(string(b)), nil
	}
	tok := randHex(32)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return "", err
	}
	if err := atomicWriteFile(path, []byte(tok+"\n"), 0600); err != nil {
		return "", err
	}
	return tok, nil
}

type ctxKey int

const ctxTCP ctxKey = 1

// requireAuth rejects TCP requests without the bearer token. /health stays
// open so clients can detect a running daemon before reading the token.
func requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Context().Value(ctxTCP) == true && r.URL.Path != "/health" {
			got, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !bearer || daemonToken == "" || subtle.ConstantTimeCompare([]byte(got), []byte(daemonToken)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		// Browsers can reach 127.0.0.1; refuse anything that looks like one.
		if r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Mode") != "" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func daemonLog(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[station-daemon] "+time.Now().Format("15:04:05.000")+" "+format+"\n", args...)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set(hdrContentType, mimeJSON)
	_ = json.NewEncoder(w).Encode(v)
}

var errNotFound = errors.New("not found")

// tracer logs step timings when STATION_TRACE=1. Disabled tracers cost one
// branch per mark.
type tracer struct {
	on    bool
	label string
	t0    time.Time
	last  time.Time
}

func newTracer(label string) *tracer {
	t := &tracer{on: os.Getenv("STATION_TRACE") == "1", label: label}
	if t.on {
		t.t0 = time.Now()
		t.last = t.t0
	}
	return t
}

func (t *tracer) mark(step string) {
	if !t.on {
		return
	}
	now := time.Now()
	daemonLog("%s: %-14s +%7.3f ms (%7.3f)", t.label, step, float64(now.Sub(t.last).Microseconds())/1000, float64(now.Sub(t.t0).Microseconds())/1000)
	t.last = now
}

func isProxyProcess(rec *SlotRecord) bool {
	if rec.PID < 1 {
		return false
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", rec.PID))
	args := strings.Split(string(data), "\x00")
	return err == nil && len(args) >= 3 && args[1] == proxyMagic && args[2] == rec.App
}

// Follow one container inode only. A removed record ends the stream instead
// of attaching a client to a newly deployed application with the same name.
func followContainerLog(w http.ResponseWriter, r *http.Request, id string, n int) {
	f, err := os.Open(logPath(id))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	end, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		http.Error(w, "log unavailable", 500)
		return
	}
	offset := max(int64(0), end-16384)
	if _, err = f.Seek(offset, io.SeekStart); err != nil {
		http.Error(w, "seek failed", 500)
		return
	}
	data, err := io.ReadAll(io.LimitReader(f, end-offset))
	if err != nil {
		return
	}
	lines := strings.SplitAfter(string(data), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if _, err = io.WriteString(w, strings.Join(lines[max(0, len(lines)-n):], "")); err != nil {
		return
	}
	daemonFlush(w)
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	buf := make([]byte, 32<<10)
	for {
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
		}
		count, err := f.Read(buf)
		if count > 0 {
			if _, e := w.Write(buf[:count]); e != nil {
				return
			}
			daemonFlush(w)
			continue
		}
		if err != io.EOF {
			return
		}
		if _, err = os.Stat(configPath(id)); err != nil {
			return
		}
	}
}
