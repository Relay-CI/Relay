package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Docker restarts a proxy that crashes. The healer covers what Docker cannot:
// a proxy that was removed or stopped, one that runs without answering, and
// lanes whose proxy still has the config of an earlier relayd.

const (
	edgeHealInterval    = 5 * time.Second
	edgeHealMaxBackoff  = 5 * time.Minute
	edgeHealMaxAttempts = 10
	edgeHealGiveUpPause = 30 * time.Minute
	edgeProbeFailures   = 3
	globalProxyName     = "relay-global-proxy"
)

// edgeHealState is one proxy's repair history. Only the healer uses it.
type edgeHealState struct {
	synced   bool // config of this relayd version has been applied
	probes   int  // consecutive failed health probes
	failures int
	next     time.Time
}

func (h *edgeHealState) failed(now time.Time) {
	h.failures++
	if h.failures >= edgeHealMaxAttempts {
		h.next = now.Add(edgeHealGiveUpPause)
		return
	}
	h.next = now.Add(min(edgeHealInterval<<(h.failures-1), edgeHealMaxBackoff))
}

func (h *edgeHealState) recovered() {
	h.synced, h.probes, h.failures, h.next = true, 0, 0, time.Time{}
}

// runningContainers lists running containers, or an error when Docker itself
// does not answer. An outage must not look like missing proxies.
func (s *Server) runningContainers(names []string) (map[string]bool, error) {
	running := map[string]bool{}
	if _, docker := s.runtime.(*DockerRuntime); !docker {
		for _, name := range names {
			running[name] = s.runtime.IsRunning(name)
		}
		return running, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "ps", "--format", "{{.Names}}").Output()
	if err != nil {
		return nil, err
	}
	for _, name := range strings.Fields(string(out)) {
		running[name] = true
	}
	return running, nil
}

func (s *Server) runEdgeHealer() {
	states := map[string]*edgeHealState{}
	for {
		s.healEdgeProxies(states, time.Now())
		time.Sleep(edgeHealInterval)
	}
}

func (s *Server) healEdgeProxies(states map[string]*edgeHealState, now time.Time) {
	rows, err := s.db.Query(`SELECT app,env,branch FROM app_state WHERE COALESCE(stopped,0)=0 AND COALESCE(current_image,'')!=''`)
	if err != nil {
		return
	}
	var lanes []*AppState
	var keys [][3]string
	for rows.Next() {
		var k [3]string
		if rows.Scan(&k[0], &k[1], &k[2]) == nil {
			keys = append(keys, k)
		}
	}
	_ = rows.Close()
	var names []string
	for _, k := range keys {
		if st, err := s.getAppState(k[0], DeployEnv(k[1]), k[2]); err == nil && st != nil {
			lanes = append(lanes, st)
			names = append(names, edgeHealName(st))
		}
	}
	wantGlobal := s.globalProxyWanted(lanes)
	if len(lanes) == 0 && !wantGlobal {
		return
	}
	running, err := s.runningContainers(append(names, globalProxyName))
	dockerDown := err != nil
	live := map[string]bool{globalProxyName: true}
	for _, st := range lanes {
		station := firstNonEmptyEngine(st.Engine) == EngineStation
		if dockerDown && !station {
			continue
		}
		key := edgeHealName(st)
		live[key] = true
		h := states[key]
		if h == nil {
			h = &edgeHealState{}
			states[key] = h
		}
		if !now.Before(h.next) {
			s.healLaneProxy(st, h, running[key], now)
		}
	}
	if !dockerDown {
		for key := range states {
			if !live[key] {
				delete(states, key)
			}
		}
	}
	if !wantGlobal || dockerDown {
		return
	}
	h := states[globalProxyName]
	if h == nil {
		// Startup applies the global routes itself. Look from the next pass.
		states[globalProxyName] = &edgeHealState{next: now.Add(6 * edgeHealInterval)}
		return
	}
	if running[globalProxyName] || now.Before(h.next) {
		return
	}
	s.reportHeal(h, globalProxyName, "", "missing", now, func() error {
		if err := s.ensureGlobalProxy(); err != nil && !globalProxyConfigApplied(err) {
			return err
		}
		return nil
	})
}

func edgeHealName(st *AppState) string {
	if directMode(st.Mode) {
		return directProxyContainerName(st.App, st.Env, st.Branch)
	}
	return appBaseContainerName(st.App, st.Env, st.Branch)
}

func (s *Server) globalProxyWanted(lanes []*AppState) bool {
	for _, st := range lanes {
		if st.PublicHost != "" || len(st.PublicHosts) > 0 {
			return true
		}
	}
	return s.serverDashboardHost() != "" || len(s.serverCustomHostRules()) > 0
}

// healLaneProxy repairs one lane. Deploys and lifecycle requests own the lane
// while they run, so a busy lane is looked at again on the next pass.
func (s *Server) healLaneProxy(st *AppState, h *edgeHealState, running bool, now time.Time) {
	station := firstNonEmptyEngine(st.Engine) == EngineStation
	reason := ""
	switch {
	case station:
		// The Station daemon restarts its own proxies.
		if h.synced || directMode(st.Mode) {
			return
		}
		reason = "sync"
	case !running:
		reason = "missing"
	case directMode(st.Mode):
		h.recovered()
		return
	case !h.synced:
		reason = "sync"
	default:
		if s.edgeProxyAnswers(st) {
			h.recovered()
			return
		}
		if h.probes++; h.probes < edgeProbeFailures {
			return
		}
		reason = "not answering"
	}
	release, ok := s.claimLane(st.App, st.Env, st.Branch)
	if !ok {
		return
	}
	defer release()
	lock := s.edgeProxyLock(st.App, st.Env, st.Branch)
	lock.Lock()
	defer lock.Unlock()
	// Read again under the lock: the lane may have changed since the scan.
	st, err := s.getAppState(st.App, st.Env, st.Branch)
	if err != nil || st == nil || st.Stopped {
		return
	}
	if directMode(st.Mode) {
		s.healDirectProxy(st, h, now)
		return
	}
	engine := s.runtimeForEngine(st.Engine)
	slot := s.currentActiveSlotWithRuntime(engine, st.App, st.Env, st.Branch, st)
	if slot == "" || !engine.IsRunning(appSlotContainerName(st.App, st.Env, st.Branch, slot)) {
		return // nothing to route to yet; the slot reconciler or a deploy comes first
	}
	if reason == "sync" {
		if !station && s.edgeConfigCurrent(st, slot) {
			h.recovered()
			return
		}
		if err := s.refreshLiveLaneTrafficPolicyLocked(st, st); err != nil {
			h.failed(now)
			fmt.Fprintf(os.Stderr, "edge proxy %s: apply current config: %v\n", edgeHealName(st), err)
			return
		}
		h.recovered()
		return
	}
	s.reportHeal(h, edgeHealName(st), st.App, reason, now, func() error { return s.restoreLaneProxy(st, slot, reason != "missing") })
}

func (s *Server) reportHeal(h *edgeHealState, name, app, reason string, now time.Time, repair func() error) {
	err := repair()
	if err == nil {
		h.recovered()
		fmt.Printf("edge proxy %s was %s; restored\n", name, reason)
		s.auditLog("relay-healer", "proxy.restored", app, fmt.Sprintf("proxy=%s reason=%s", name, reason))
		return
	}
	h.failed(now)
	fmt.Fprintf(os.Stderr, "edge proxy %s is %s; attempt %d failed, next in %s: %v\n", name, reason, h.failures, h.next.Sub(now).Round(time.Second), err)
	if h.failures == 1 || h.failures == edgeHealMaxAttempts {
		s.auditLog("relay-healer", "proxy.restore_failed", app, fmt.Sprintf("proxy=%s reason=%s attempts=%d err=%v", name, reason, h.failures, err))
	}
}

// restoreLaneProxy starts the lane's Docker proxy again. The container name is
// fixed, so there is never a second one, and Docker refuses a taken host port.
func (s *Server) restoreLaneProxy(st *AppState, slot string, recreate bool) error {
	network := appNetworkName(st.App, st.Env, st.Branch)
	if err := s.runtime.EnsureNetwork(network); err != nil {
		return err
	}
	name := appBaseContainerName(st.App, st.Env, st.Branch)
	mode := firstNonEmpty(strings.ToLower(strings.TrimSpace(st.Mode)), "port")
	hostPort := firstNonZero(st.HostPort, defaultHostPort(st.Env))
	standby := normalizeActiveSlot(st.StandbySlot)
	start := func() error {
		return s.ensureEdgeProxyLocked(nil, st.App, st.Env, st.Branch, network, slot, standby, firstNonZero(st.ServicePort, 3000), hostPort, mode,
			firstNonEmpty(normalizeTrafficMode(st.TrafficMode), "edge"), st.PublicHost, st.TrafficSplitPercent, recreate)
	}
	err := start()
	if err == nil || recreate {
		return err
	}
	// The generated config does not start. Fall back to the last one that did,
	// unless it enforced different access rules.
	good, readErr := os.ReadFile(s.loadedEdgeConfigPath(st.App, st.Env, st.Branch))
	signature := "# relay-access " + s.laneEdgePolicy(st.App, st.Env, st.Branch, mode).signature() + "\n"
	if readErr == nil && strings.HasPrefix(string(good), signature) {
		s.runtime.Remove(name)
		if os.WriteFile(s.edgeProxyConfigPath(st.App, st.Env, st.Branch), good, 0644) == nil &&
			s.runtime.RunDetached(s.edgeProxySpec(st.App, st.Env, st.Branch, network, hostPort, mode, st.PublicHost)) == nil &&
			s.waitForEdgeProxyReady(nil, name) == nil {
			return nil
		}
	}
	s.runtime.Remove(name) // Docker keeps the container it could not start
	return err
}

func (s *Server) healDirectProxy(st *AppState, h *edgeHealState, now time.Time) {
	config := s.directProxyConfigPath(st.App, st.Env, st.Branch)
	slot := normalizeActiveSlot(st.ActiveSlot)
	text, err := os.ReadFile(config)
	if err != nil || slot == "" || firstNonEmptyEngine(st.Engine) != EngineDocker ||
		!strings.Contains(string(text), "proxy_pass "+s.slotUpstreamHost(st.App, st.Env, st.Branch, slot)+":") ||
		!s.runtime.IsRunning(appSlotContainerName(st.App, st.Env, st.Branch, slot)) || s.runtime.PublishedPort(appSlotContainerName(st.App, st.Env, st.Branch, slot), st.ServicePort) == st.HostPort {
		h.recovered() // this lane publishes its port without a proxy
		h.next = now.Add(6 * edgeHealInterval)
		return
	}
	s.reportHeal(h, directProxyContainerName(st.App, st.Env, st.Branch), st.App, "missing", now, func() error {
		name := directProxyContainerName(st.App, st.Env, st.Branch)
		network := appNetworkName(st.App, st.Env, st.Branch)
		s.runtime.Remove(name)
		if err := s.runtime.EnsureNetwork(network); err != nil {
			return err
		}
		if err := s.runtime.RunDetached(s.directProxySpec(DeployRequest{App: st.App, Env: st.Env, Branch: st.Branch, Mode: st.Mode, HostPort: st.HostPort}, network, config)); err != nil {
			s.runtime.Remove(name)
			return err
		}
		return nil
	})
}

// edgeProxyAnswers probes the proxy itself, not the app behind it.
func (s *Server) edgeProxyAnswers(st *AppState) bool {
	mode := firstNonEmpty(strings.ToLower(strings.TrimSpace(st.Mode)), "port")
	if mode != "port" && strings.TrimSpace(st.PublicHost) == "" {
		return true // not published, so not reachable from here
	}
	port := firstNonZero(st.HostPort, defaultHostPort(st.Env))
	return runtimeHTTPReadyOnPath(net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), edgeProxyHealthPath)
}

func (s *Server) loadedEdgeConfigPath(app string, env DeployEnv, branch string) string {
	return s.edgeProxyConfigPath(app, env, branch) + ".loaded"
}

// saveLoadedEdgeConfig keeps the last config a proxy is known to run.
func (s *Server) saveLoadedEdgeConfig(app string, env DeployEnv, branch, text string) {
	path := s.loadedEdgeConfigPath(app, env, branch)
	if os.WriteFile(path+".tmp", []byte(text), 0600) == nil {
		_ = os.Rename(path+".tmp", path)
	}
}

// edgeConfigCurrent reports whether the running proxy already has the config
// this relayd would write, so a restart of relayd does not touch it.
func (s *Server) edgeConfigCurrent(st *AppState, slot string) bool {
	standby := normalizeActiveSlot(st.StandbySlot)
	mode := firstNonEmpty(strings.ToLower(strings.TrimSpace(st.Mode)), "port")
	want, err := s.renderEdgeProxyConfig(st.App, st.Env, st.Branch, slot, standby, firstNonZero(st.ServicePort, 3000), mode,
		firstNonEmpty(normalizeTrafficMode(st.TrafficMode), "edge"), st.TrafficSplitPercent)
	if err != nil {
		return false
	}
	loaded, err := os.ReadFile(s.loadedEdgeConfigPath(st.App, st.Env, st.Branch))
	if err != nil || string(loaded) != want {
		return false
	}
	file, err := os.ReadFile(s.edgeProxyConfigPath(st.App, st.Env, st.Branch))
	return err == nil && string(file) == want
}

// stopGracefully closes the listener on SIGTERM, so edge proxies route around
// relayd at once, and lets requests relayd is carrying finish. A second signal
// ends the process immediately.
func stopGracefully(server *http.Server) <-chan struct{} {
	done := make(chan struct{})
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		defer close(done)
		<-signals
		signal.Stop(signals)
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		closed := make(chan struct{})
		go func() {
			// Shutdown also waits for dashboard streams, which never end.
			if err := server.Shutdown(ctx); err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
				fmt.Fprintf(os.Stderr, "stop: %v\n", err)
			}
			close(closed)
		}()
		time.Sleep(200 * time.Millisecond)
		for totalEdgeRequests() > 0 {
			select {
			case <-ctx.Done():
				return
			case <-closed:
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}()
	return done
}
