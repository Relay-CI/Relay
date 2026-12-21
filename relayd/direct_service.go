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
	if engine != EngineDocker {
		return fmt.Errorf("direct services require the Docker engine")
	}
	if req.Variant != "" || req.Replicas > 1 || req.TrafficMode == "session" {
		return fmt.Errorf("direct services require a single replica without variants or session routing")
	}
	if req.ReadinessPath != "" || req.PublicHost != "" || len(req.PublicHosts) > 0 {
		return fmt.Errorf("remove HTTP hostnames and readiness_path for %s mode", req.Mode)
	}
	if st != nil {
		if st.PublicHost != "" || len(st.PublicHosts) > 0 || st.StandbySlot != "" {
			return fmt.Errorf("clear HTTP hosts and drain any standby before deploying a direct service")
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
		kept := spec.Env[:0]
		for _, item := range spec.Env {
			k, v, _ := strings.Cut(item, "=")
			switch k {
			case "RELAY_TURN_MIN_PORT":
				lo, _ = strconv.Atoi(v)
			case "RELAY_TURN_MAX_PORT":
				hi, _ = strconv.Atoi(v)
			default:
				kept = append(kept, item)
			}
		}
		if lo < 1024 || hi > 65535 || lo > hi || hi-lo >= 512 || (req.HostPort >= lo && req.HostPort <= hi) || (req.ServicePort >= lo && req.ServicePort <= hi) {
			return fmt.Errorf("TURN relay range must be 1-512 ports within 1024-65535 and exclude the listener")
		}
		spec.PortBindings = append(spec.PortBindings, fmt.Sprintf("%d-%d:%d-%d/udp", lo, hi, lo, hi))
		spec.Env = append(kept, fmt.Sprintf("RELAY_TURN_MIN_PORT=%d", lo), fmt.Sprintf("RELAY_TURN_MAX_PORT=%d", hi))
	}
	return nil
}

// Use the container network namespace on a local Linux Docker host.
// A UDP connect alone cannot tell whether anything is listening.
func udpBound(pid, port int) bool {
	for _, file := range []string{"udp", "udp6"} {
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/net/%s", pid, file))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			addr, p, _ := strings.Cut(fields[1], ":")
			if p == fmt.Sprintf("%04X", port) && addr != "0100007F" && addr != "00000000000000000000000001000000" {
				return true
			}
		}
	}
	return false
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
	for time.Since(start) < timeout {
		var state struct {
			Status string
			Pid    int
			Health *struct{ Status string }
		}
		out, err := exec.Command("docker", "inspect", "--format", "{{json .State}}", name).Output()
		if err != nil || json.Unmarshal(out, &state) != nil {
			return fmt.Errorf("cannot inspect %s", name)
		}
		if state.Status != "running" {
			return fmt.Errorf("%s is %s", name, state.Status)
		}
		if state.Health != nil {
			if state.Health.Status == "healthy" {
				return nil
			}
			reason = "Docker health check: " + state.Health.Status
		} else if mode == "worker" {
			if time.Since(start) >= 2*time.Second {
				return nil
			}
			reason = "waiting for stable worker"
		} else if mode != "tcp" && !udpBound(state.Pid, port) {
			reason = fmt.Sprintf("UDP port %d not bound or /proc unavailable. For remote Docker use a HEALTHCHECK", port)
		} else if mode == "udp" {
			return nil
		} else {
			reason = fmt.Sprintf("TCP port %d not accepting connections", port)
			if ip := r.ContainerIP(name); ip != "" {
				conn, err := net.DialTimeout("tcp", net.JoinHostPort(ip, strconv.Itoa(port)), time.Second)
				if err == nil {
					conn.Close()
					return nil
				}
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
	spec := s.buildAppContainerSpec(s.runtime, req.App, req.Env, req.Branch, name, image, req.ServicePort, network, env)
	if err := directBindings(req, &spec); err != nil {
		return err
	}
	if log != nil {
		log("direct %s service: Docker port bindings %v (no HTTP proxy)", req.Mode, spec.PortBindings)
	}
	running := active != "" && s.runtime.IsRunning(old)
	if running {
		if !directMode(st.Mode) {
			return fmt.Errorf("stop the HTTP lane before switching to direct ports")
		}
		if err := rt.stopDirect(old); err != nil {
			return err
		}
	}
	restore := func(cause error) error {
		s.runtime.Remove(name)
		if running {
			if err := rt.startDirect(old); err != nil {
				return fmt.Errorf("%w. Previous container restart failed: %v", cause, err)
			}
			if log != nil {
				log("restarted previous container %s", old)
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
	st.ActiveSlot, st.Mode, st.ServicePort, st.HostPort = next, req.Mode, req.ServicePort, req.HostPort
	st.HostPortExplicit = req.Mode != "worker"
	st.StandbySlot, st.DrainUntil, st.TrafficSplitPercent = "", 0, 100
	st.RolloutStatus, st.RolloutStartedAt, st.RolloutDeployID = "", 0, ""
	if err := s.saveAppState(st); err != nil {
		return restore(err)
	}
	if active != "" {
		s.removeSlotContainers(s.runtime, req.App, req.Env, req.Branch, active)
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
	if st != nil && directMode(st.Mode) != directMode(req.Mode) && !st.Stopped && st.CurrentImage != "" {
		return fmt.Errorf("stop this lane before switching between HTTP and direct services")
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
	if st == nil {
		st = &AppState{AccessPolicy: s.lanePolicy(req.Env).DefaultAccessPolicy}
	}
	return validateDirect(*req, engine, st)
}
