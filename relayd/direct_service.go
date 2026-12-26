package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func directMode(mode string) bool {
	switch mode {
	case "tcp", "udp", "tcp+udp", "turn", "worker":
		return true
	}
	return false
}

func validateDirect(req DeployRequest, engine string, st *AppState) error {
	if engine == EngineStation {
		if req.Mode != "worker" && req.Mode != "tcp" {
			return fmt.Errorf("Station direct services support tcp and worker only")
		}
		if req.DirectProxy != nil && req.DirectProxy.ProxyProtocol {
			return fmt.Errorf("Station does not implement PROXY protocol")
		}
	} else if engine != EngineDocker {
		return fmt.Errorf("unsupported engine for direct service")
	}
	if req.Variant != "" || req.Replicas > 1 || req.TrafficMode == "session" {
		return fmt.Errorf("direct services require a single replica without variants or session routing")
	}
	if req.ReadinessPath != "" || req.PublicHost != "" || len(req.PublicHosts) > 0 {
		return fmt.Errorf("%s mode cannot use HTTP hostnames or readiness_path. Remove them, or deploy with --switch-mode to clear the lane's hostnames", req.Mode)
	}
	if st != nil {
		if st.PublicHost != "" || len(st.PublicHosts) > 0 || st.StandbySlot != "" {
			return fmt.Errorf("this lane still has HTTP hostnames or a draining release. Deploy with --switch-mode to clear them")
		}
		if engine == EngineStation && req.Mode == "tcp" && strings.TrimSpace(st.IPAllowlist) != "" {
			return fmt.Errorf("Station TCP cannot enforce an HTTP IP allowlist")
		}
		if req.Mode != "worker" && st.AccessPolicy != "" && st.AccessPolicy != AccessPolicyPublic {
			return fmt.Errorf("direct ports bypass HTTP authentication. Select a public lane or use an HTTP route")
		}
	}
	if req.Mode != "worker" && (req.HostPort < 1024 || req.HostPort > 65535 || req.ServicePort < 1 || req.ServicePort > 65535) {
		return fmt.Errorf("direct services require a host port from 1024 to 65535 and a service port from 1 to 65535")
	}
	return nil
}

// Docker publishes the socket directly. Relay never terminates TLS or
// interprets application traffic on these ports.
func directBindings(req DeployRequest, spec *ContainerSpec) error {
	spec.PortBindings = nil
	// The app must see the same listener Relay publishes and probes.
	filtered := spec.Env[:0]
	for _, item := range spec.Env {
		if !strings.HasPrefix(item, "PORT=") {
			filtered = append(filtered, item)
		}
	}
	spec.Env = append(filtered, fmt.Sprintf("PORT=%d", req.ServicePort))
	if req.Mode == "worker" {
		return nil
	}
	pair := fmt.Sprintf("%d:%d", req.HostPort, req.ServicePort)
	if req.Mode != "udp" {
		spec.PortBindings = append(spec.PortBindings, pair+"/tcp")
	}
	if req.Mode != "tcp" {
		spec.PortBindings = append(spec.PortBindings, pair+"/udp")
	}
	if req.Mode == "turn" {
		lo, hi := 49160, 49200
		tlsPort, hasCert, hasKey := turnTLSContainerPort, false, false
		kept := spec.Env[:0]
		for _, item := range spec.Env {
			k, v, _ := strings.Cut(item, "=")
			switch k {
			case "RELAY_TURN_MIN_PORT":
				lo, _ = strconv.Atoi(v)
			case "RELAY_TURN_MAX_PORT":
				hi, _ = strconv.Atoi(v)
			case "RELAY_TURN_TLS_PORT":
				tlsPort, _ = strconv.Atoi(v)
			default:
				hasCert = hasCert || (k == "TURN_TLS_CERT" && strings.TrimSpace(v) != "")
				hasKey = hasKey || (k == "TURN_TLS_KEY" && strings.TrimSpace(v) != "")
				kept = append(kept, item)
			}
		}
		if lo < 1024 || hi > 65535 || lo > hi || hi-lo >= 512 || (req.HostPort >= lo && req.HostPort <= hi) || (req.ServicePort >= lo && req.ServicePort <= hi) {
			return fmt.Errorf("TURN relay range must be 1-512 ports within 1024-65535 and exclude the listener")
		}
		spec.PortBindings = append(spec.PortBindings, fmt.Sprintf("%d-%d:%d-%d/udp", lo, hi, lo, hi))
		spec.Env = append(kept, fmt.Sprintf("RELAY_TURN_MIN_PORT=%d", lo), fmt.Sprintf("RELAY_TURN_MAX_PORT=%d", hi))
		if hasCert != hasKey {
			return fmt.Errorf("set both TURN_TLS_CERT and TURN_TLS_KEY to enable TURN over TLS")
		}
		if hasCert {
			// 443 is allowed because it is the port strict networks let through.
			// Coturn still listens on 5349 inside the container, as a non-root user.
			if (tlsPort != 443 && (tlsPort < 1024 || tlsPort > 65535)) || tlsPort == req.HostPort || (tlsPort >= lo && tlsPort <= hi) {
				return fmt.Errorf("RELAY_TURN_TLS_PORT must be 443 or 1024-65535 and differ from the listener and relay range")
			}
			if req.ServicePort == turnTLSContainerPort || (turnTLSContainerPort >= lo && turnTLSContainerPort <= hi) {
				return fmt.Errorf("port %d is reserved for the TURN TLS listener inside the container", turnTLSContainerPort)
			}
			spec.PortBindings = append(spec.PortBindings, fmt.Sprintf("%d:%d/tcp", tlsPort, turnTLSContainerPort))
		}
	}
	return nil
}

const turnTLSContainerPort = 5349

// socketBound reads /proc/net/{tcp,udp}[6] text. For TCP it requires the
// LISTEN state (0A). Loopback-only listeners do not count: Docker forwards to
// the container's network interface, not to 127.0.0.1.
func socketBound(procNet string, port int, tcp bool) bool {
	want := fmt.Sprintf("%04X", port)
	for _, line := range strings.Split(procNet, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		addr, p, ok := strings.Cut(fields[1], ":")
		if !ok || p != want || addr == "0100007F" || addr == "00000000000000000000000001000000" {
			continue
		}
		if !tcp || fields[3] == "0A" {
			return true
		}
	}
	return false
}

// localProcNet reads the container's sockets through /proc on this machine.
// It only trusts the PID when its cgroup names the container, because on a
// remote Docker host or Docker Desktop the same PID is an unrelated process.
func localProcNet(pid int, containerID string, files ...string) (string, bool) {
	if pid <= 0 || len(containerID) < 12 {
		return "", false
	}
	cgroup, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil || !strings.Contains(string(cgroup), containerID) {
		return "", false
	}
	var out strings.Builder
	for _, file := range files {
		if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/net/%s", pid, file)); err == nil {
			out.Write(data)
		}
	}
	return out.String(), true
}

// probeProcNet reads /proc/net from a throwaway container that joins the
// app's network namespace. It works on remote Docker hosts and with images
// that have no shell. RELAY_PROBE_IMAGE overrides the helper image.
func probeProcNet(name string, files ...string) (string, error) {
	paths := make([]string, len(files))
	for i, file := range files {
		paths[i] = "/proc/net/" + file
	}
	args := []string{"run", "--rm", "--network", "container:" + name, "--cap-drop", "ALL", "--read-only",
		"--entrypoint", "sh", getenv("RELAY_PROBE_IMAGE", "busybox:1.36"), "-c", "cat " + strings.Join(paths, " ") + " 2>/dev/null; true"}
	out, err := exec.Command("docker", args...).Output()
	if err != nil {
		return "", fmt.Errorf("probe container: %w", err)
	}
	return string(out), nil
}

type directRuntime interface {
	stopDirect(string) error
	startDirect(string) error
	readyDirect(string, string, int, time.Duration) error
}

func (r *DockerRuntime) stopDirect(name string) error {
	out, err := exec.Command("docker", "stop", "--time", "10", name).CombinedOutput()
	if err != nil {
		return fmt.Errorf("stop %s: %w (%s)", name, err, out)
	}
	return nil
}
func (r *DockerRuntime) startDirect(name string) error {
	return exec.Command("docker", "start", name).Run()
}
func (r *DockerRuntime) readyDirect(name, mode string, port int, timeout time.Duration) error {
	start := time.Now()
	reason := "waiting for container"
	useLocal := true
	for time.Since(start) < timeout {
		var info struct {
			ID    string `json:"Id"`
			State struct {
				Status string
				Pid    int
				Health *struct{ Status string }
			}
		}
		out, err := exec.Command("docker", "inspect", "--format", "{{json .}}", name).Output()
		if err != nil || json.Unmarshal(out, &info) != nil {
			return fmt.Errorf("cannot inspect %s", name)
		}
		state := info.State
		if state.Status != "running" {
			return fmt.Errorf("%s is %s", name, state.Status)
		}
		bound := func(tcp bool) (bool, string) {
			files := []string{"udp", "udp6"}
			if tcp {
				files = []string{"tcp", "tcp6"}
			}
			if useLocal {
				if text, ok := localProcNet(state.Pid, info.ID, files...); ok {
					return socketBound(text, port, tcp), ""
				}
				useLocal = false
			}
			text, err := probeProcNet(name, files...)
			if err != nil {
				return false, err.Error() + ". Add a Docker HEALTHCHECK or set RELAY_PROBE_IMAGE to an image the host can pull"
			}
			return socketBound(text, port, tcp), ""
		}
		switch {
		case state.Health != nil:
			if state.Health.Status == "healthy" {
				return nil
			}
			reason = "Docker health check: " + state.Health.Status
		case mode == "worker":
			if time.Since(start) >= 2*time.Second {
				return nil
			}
			reason = "waiting for stable worker"
		default:
			ready := true
			if mode != "tcp" {
				ok, why := bound(false)
				ready = ok
				reason = firstNonEmpty(why, fmt.Sprintf("UDP port %d is not bound on a container interface", port))
			}
			if ready && mode != "udp" {
				ready = false
				reason = fmt.Sprintf("TCP port %d is not listening on a container interface", port)
				if ip := r.ContainerIP(name); ip != "" {
					if conn, err := net.DialTimeout("tcp", net.JoinHostPort(ip, strconv.Itoa(port)), time.Second); err == nil {
						conn.Close()
						ready = true
					}
				}
				if !ready {
					// The container IP is unreachable from a remote Docker host.
					ok, why := bound(true)
					ready = ok
					reason = firstNonEmpty(why, reason)
				}
			}
			if ready {
				return nil
			}
		}
		time.Sleep(400 * time.Millisecond)
	}
	return fmt.Errorf("%s: %s", name, reason)
}

func (s *Server) swapDirect(log func(string, ...any), req DeployRequest, image, network string, env map[string]string) error {
	rt, ok := s.runtime.(directRuntime)
	if !ok {
		return fmt.Errorf("runtime does not support direct services")
	}
	lock := s.edgeProxyLock(req.App, req.Env, req.Branch)
	lock.Lock()
	defer lock.Unlock()
	st, err := s.getAppState(req.App, req.Env, req.Branch)
	if err != nil {
		return fmt.Errorf("load lane: %w", err)
	}
	if err := validateDirect(req, EngineDocker, st); err != nil {
		return err
	}
	if s.runtime.IsRunning(appBaseContainerName(req.App, req.Env, req.Branch)) {
		return fmt.Errorf("stop the HTTP lane before switching to direct ports")
	}
	active := s.currentActiveSlot(req.App, req.Env, req.Branch, st)
	next := nextActiveSlot(active)
	old := appSlotContainerName(req.App, req.Env, req.Branch, active)
	name := appSlotContainerName(req.App, req.Env, req.Branch, next)
	spec, err := s.buildAppContainerSpec(s.runtime, req.App, req.Env, req.Branch, name, image, req.ServicePort, network, env)
	if err != nil {
		return err
	}
	if err := directBindings(req, &spec); err != nil {
		return err
	}
	proxy := s.getDirectProxy(req.App, req.Env, req.Branch)
	if req.DirectProxy != nil {
		proxy = *req.DirectProxy
	}
	if log != nil && proxy.Enabled {
		log("direct %s service: published through the zero-downtime proxy, drain %ds", req.Mode, proxy.DrainSeconds)
	} else if log != nil {
		log("direct %s service: Docker port bindings %v (no HTTP proxy)", req.Mode, spec.PortBindings)
	}
	running := active != "" && s.runtime.IsRunning(old)
	if running && !directMode(st.Mode) {
		return fmt.Errorf("stop the HTTP lane before switching to direct ports")
	}
	proxyName := directProxyContainerName(req.App, req.Env, req.Branch)
	proxyRunning := s.runtime.IsRunning(proxyName)
	commit := func() error {
		st.ActiveSlot, st.Mode, st.ServicePort, st.HostPort = next, req.Mode, req.ServicePort, req.HostPort
		st.HostPortExplicit = req.Mode != "worker"
		st.StandbySlot, st.DrainUntil, st.TrafficSplitPercent = "", 0, 100
		st.RolloutStatus, st.RolloutStartedAt, st.RolloutDeployID = "", 0, ""
		if err := s.saveAppState(st); err != nil {
			return err
		}
		return s.saveDirectProxy(req.App, req.Env, req.Branch, proxy)
	}
	if proxy.Enabled {
		return s.swapDirectProxied(log, rt, req, st, spec, network, proxy, active, old, running, proxyRunning, commit)
	}

	// Without the proxy the app owns the host port, so whatever holds it now
	// (the previous release, or a proxy left from zero_downtime) stops first.
	var blockers []string
	if running {
		blockers = append(blockers, old)
	}
	if proxyRunning {
		blockers = append(blockers, proxyName)
	}
	for _, b := range blockers {
		if err := rt.stopDirect(b); err != nil {
			return err
		}
	}
	restore := func(cause error) error {
		s.runtime.Remove(name)
		for _, b := range blockers {
			if err := rt.startDirect(b); err != nil {
				return fmt.Errorf("%w. Restarting %s failed: %v", cause, b, err)
			}
			if log != nil {
				log("restarted previous container %s", b)
			}
		}
		return cause
	}
	s.removeSlotContainers(s.runtime, req.App, req.Env, req.Branch, next)
	if err := s.runtime.RunDetached(spec); err != nil {
		return restore(err)
	}
	if err := rt.readyDirect(name, req.Mode, req.ServicePort, s.rolloutReadyTimeoutDuration()); err != nil {
		logRuntimeContainerDiagnostics(s.runtime, log, name)
		return restore(err)
	}
	if err := commit(); err != nil {
		return restore(err)
	}
	if proxyRunning {
		s.runtime.Remove(proxyName)
	}
	if active != "" {
		s.removeSlotContainers(s.runtime, req.App, req.Env, req.Branch, active)
	}
	return nil
}

// swapDirectProxied starts the new release without host ports, then moves the
// proxy to it. A failed release never touches the running one. The only
// interruption is the first deploy that moves a lane onto the proxy, because
// the old container holds the host port until the proxy takes it over.
func (s *Server) swapDirectProxied(log func(string, ...any), rt directRuntime, req DeployRequest, st *AppState, spec ContainerSpec, network string, proxy directProxySettings, active, old string, running, proxyRunning bool, commit func() error) error {
	name := spec.Name
	spec.PortBindings = nil
	s.removeSlotContainers(s.runtime, req.App, req.Env, req.Branch, nextActiveSlot(active))
	if err := s.runtime.RunDetached(spec); err != nil {
		return err
	}
	if err := rt.readyDirect(name, req.Mode, req.ServicePort, s.rolloutReadyTimeoutDuration()); err != nil {
		logRuntimeContainerDiagnostics(s.runtime, log, name)
		s.runtime.Remove(name)
		return err
	}
	proxyName := directProxyContainerName(req.App, req.Env, req.Branch)
	configPath := s.directProxyConfigPath(req.App, req.Env, req.Branch)
	conf := directProxyConfig(req.Mode, req.HostPort, name, req.ServicePort, proxy)
	oldHoldsPorts := running && !proxyRunning
	// Docker cannot change a running container's published ports, so a new
	// host port or protocol means replacing the proxy itself.
	var previousProxy *ContainerSpec
	if proxyRunning && (st.HostPort != req.HostPort || st.Mode != req.Mode) {
		prev := req
		prev.HostPort, prev.Mode = st.HostPort, st.Mode
		spec := s.directProxySpec(prev, network, configPath)
		previousProxy = &spec
		if log != nil {
			log("zero-downtime: replacing proxy %s to publish %s port %d (one short interruption)", proxyName, req.Mode, req.HostPort)
		}
		proxyRunning = false
	}
	if proxyRunning {
		if log != nil {
			log("zero-downtime: proxy %s now sends new connections to %s", proxyName, name)
		}
		if err := s.reloadDirectProxy(proxyName, configPath, conf); err != nil {
			s.runtime.Remove(name)
			return err
		}
	} else {
		previousConf, _ := os.ReadFile(configPath)
		if err := os.WriteFile(configPath, []byte(conf), 0644); err != nil {
			s.runtime.Remove(name)
			return err
		}
		if oldHoldsPorts {
			if log != nil {
				log("zero-downtime: moving port %d from %s to proxy %s (one short interruption)", req.HostPort, old, proxyName)
			}
			if err := rt.stopDirect(old); err != nil {
				s.runtime.Remove(name)
				return err
			}
		}
		fail := func(cause error) error {
			s.runtime.Remove(proxyName)
			s.runtime.Remove(name)
			if previousProxy != nil {
				_ = os.WriteFile(configPath, previousConf, 0644)
				if err := s.runtime.RunDetached(*previousProxy); err != nil {
					return fmt.Errorf("%w. Restoring the previous proxy failed: %v", cause, err)
				}
			}
			if oldHoldsPorts {
				if err := rt.startDirect(old); err != nil {
					return fmt.Errorf("%w. Restarting %s failed: %v", cause, old, err)
				}
			}
			return cause
		}
		s.runtime.Remove(proxyName)
		if err := s.runtime.RunDetached(s.directProxySpec(req, network, configPath)); err != nil {
			return fail(fmt.Errorf("start proxy: %w", err))
		}
		if err := rt.readyDirect(proxyName, req.Mode, req.HostPort, 30*time.Second); err != nil {
			logRuntimeContainerDiagnostics(s.runtime, log, proxyName)
			return fail(fmt.Errorf("proxy not ready: %w", err))
		}
	}
	if err := commit(); err != nil {
		return err
	}
	if active != "" {
		drain := time.Duration(proxy.DrainSeconds) * time.Second
		if oldHoldsPorts {
			// It never served through the proxy, so there is nothing to drain.
			drain = 0
		}
		s.retireDirectSlot(req, normalizeActiveSlot(active), drain)
	}
	return nil
}

// Ignore seeded HTTP defaults when a lane first selects a direct transport.
func (s *Server) configureService(req *DeployRequest, original DeployRequest, cfg *RelayConfig, st *AppState, engine string) error {
	if cfg == nil {
		cfg = &RelayConfig{}
	}
	configured := strings.ToLower(strings.TrimSpace(cfg.Protocol))
	if configured != "" && !directMode(configured) {
		return fmt.Errorf("unknown protocol %q. Use tcp, udp, tcp+udp, turn or worker", configured)
	}
	req.Mode = strings.ToLower(strings.TrimSpace(firstNonEmpty(original.Mode, firstNonEmpty(configured, req.Mode))))
	if st != nil && directMode(st.Mode) != directMode(req.Mode) && !st.Stopped && st.CurrentImage != "" && !original.SwitchMode {
		return fmt.Errorf("this lane runs %s. Deploy again with --switch-mode to stop it and switch to %s", firstNonEmpty(st.Mode, "HTTP"), firstNonEmpty(req.Mode, "HTTP"))
	}
	if !directMode(req.Mode) {
		return nil
	}
	req.ServicePort = firstNonZero(original.ServicePort, cfg.ServicePort)
	req.HostPort = firstNonZero(original.HostPort, cfg.HostPort)
	if st != nil && st.Mode == req.Mode {
		req.ServicePort = firstNonZero(req.ServicePort, st.ServicePort)
		req.HostPort = firstNonZero(req.HostPort, st.HostPort)
	}
	if req.Mode == "turn" {
		req.ServicePort = firstNonZero(req.ServicePort, 3478)
	}
	if req.Mode == "worker" {
		if original.HostPort != 0 || cfg.HostPort != 0 {
			return fmt.Errorf("workers do not publish host ports")
		}
		req.HostPort = 0
	} else {
		req.ServicePort = firstNonZero(req.ServicePort, req.HostPort)
		req.HostPort = firstNonZero(req.HostPort, req.ServicePort)
		req.HostPortExplicit = true
	}
	if req.Replicas == 0 {
		req.Replicas = firstNonZero(cfg.Replicas, s.laneReplicas(req.App, req.Env, req.Branch))
	}
	proxy, err := directProxyFromConfig(cfg, req.Mode)
	if err != nil {
		return err
	}
	req.DirectProxy = &proxy
	if st == nil {
		st = &AppState{AccessPolicy: s.lanePolicy(req.Env).DefaultAccessPolicy}
	}
	return validateDirect(*req, engine, st)
}

// switchLaneMode runs before configureService when a deploy asks to switch.
// It resolves the target mode the same way configureService does, then
// removes whatever would block that mode: running app containers of the other
// kind, HTTP hostnames, a draining standby, and readiness_path. Companion
// services keep running. It never changes the access policy: publishing raw
// ports from a protected lane stays a decision for the user.
func (s *Server) switchLaneMode(log func(string, ...any), req *DeployRequest, original DeployRequest, cfg *RelayConfig, st *AppState) error {
	if !original.SwitchMode || st == nil {
		return nil
	}
	configured := ""
	if cfg != nil {
		configured = strings.ToLower(strings.TrimSpace(cfg.Protocol))
	}
	target := strings.ToLower(strings.TrimSpace(firstNonEmpty(original.Mode, firstNonEmpty(configured, req.Mode))))
	toDirect := directMode(target)
	hasHosts := st.PublicHost != "" || len(st.PublicHosts) > 0 || st.StandbySlot != ""
	running := !st.Stopped && st.CurrentImage != ""
	kindChanges := directMode(st.Mode) != toDirect
	if !kindChanges && !(toDirect && hasHosts) {
		return nil
	}
	if running && (kindChanges || st.StandbySlot != "") {
		if log != nil {
			log("switch mode: stopping %s containers before deploying as %s", firstNonEmpty(st.Mode, "HTTP"), target)
		}
		if firstNonEmptyEngine(st.Engine) == EngineStation {
			if err := s.stopStationLane(st.App, st.Env, st.Branch); err != nil {
				return err
			}
		} else {
			s.stopDockerAppLane(st.App, st.Env, st.Branch)
		}
	}
	if toDirect {
		if hasHosts && log != nil {
			log("switch mode: removing HTTP hostnames %s", strings.Join(append([]string{st.PublicHost}, st.PublicHosts...), " "))
		}
		if req.ReadinessPath != "" && log != nil {
			log("switch mode: ignoring readiness_path %s, which only applies to HTTP apps", req.ReadinessPath)
		}
		st.PublicHost, st.PublicHosts = "", nil
		req.PublicHost, req.PublicHosts, req.ReadinessPath = "", nil, ""
	}
	st.StandbySlot, st.DrainUntil = "", 0
	st.Mode = target
	req.Mode = target
	if err := s.saveAppState(st); err != nil {
		return fmt.Errorf("save lane before switching mode: %w", err)
	}
	return nil
}
