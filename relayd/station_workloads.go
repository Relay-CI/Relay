package main

import (
	"crypto/sha256"
	"fmt"
	"path"
	"strings"
	"time"
)

func (s *Server) stationPool(rt ContainerRuntime, p stationProxyParams, slot string) []string {
	if slot == "" {
		return nil
	}
	names := s.slotReplicaNames(p.app, p.env, p.branch, slot)
	if len(names) < 2 {
		return nil
	}
	targets := make([]string, len(names))
	for i, name := range names {
		targets[i] = stationSlotUpstream(rt, name, s.slotPort(p.app, p.env, p.branch, slot, p.servicePort))
	}
	return targets
}

func (s *Server) stationTCPReady(name string) error {
	a, err := getStationAgent()
	if err != nil || a == nil || !a.routePoolsSupported() {
		return fmt.Errorf("Station daemon with TCP routing required")
	}
	rec, err := latestStationContainerByApp(name)
	if err != nil || rec == nil {
		return fmt.Errorf("missing Station record for %s", name)
	}
	result, err := a.WaitReady(rec.ID, "", false, s.rolloutReadyTimeoutDuration())
	if err != nil {
		return err
	}
	if !result.Ready {
		return fmt.Errorf("TCP readiness: %s", result.Error)
	}
	return nil
}

func (s *Server) retireStationTCP(req DeployRequest, slot string) {
	drain := defaultDirectDrainSeconds
	if req.DirectProxy != nil {
		drain = req.DirectProxy.DrainSeconds
	}
	name := appSlotContainerName(req.App, req.Env, req.Branch, slot)
	rec, _ := latestStationContainerByApp(name)
	if rec == nil {
		return
	}
	// Slot names are reused. Stop only the generation that was retired.
	time.AfterFunc(time.Duration(drain)*time.Second, func() {
		lock := s.edgeProxyLock(req.App, req.Env, req.Branch)
		lock.Lock()
		defer lock.Unlock()
		st, err := s.getAppState(req.App, req.Env, req.Branch)
		if err != nil || st == nil || st.ActiveSlot == slot || st.Mode != "tcp" || firstNonEmptyEngine(st.Engine) != EngineStation {
			return
		}
		now, _ := latestStationContainerByApp(name)
		if now != nil && now.ID == rec.ID {
			s.removeSlotContainers(s.stationRuntime, req.App, req.Env, req.Branch, slot)
		}
	})
}

// Workers have no published ports. Stop the old consumer before launching
// the replacement, restoring its image with current secrets on failure.
func (s *Server) runStationWorker(req DeployRequest, image string, env map[string]string, network string, state *AppState) error {
	rt := s.stationRuntime
	a, err := getStationAgent()
	if err != nil || a == nil {
		return fmt.Errorf("Station daemon required for workers")
	}
	active := s.currentActiveSlotWithRuntime(rt, req.App, req.Env, req.Branch, state)
	next := nextActiveSlot(active)
	name := appSlotContainerName(req.App, req.Env, req.Branch, next)
	old := appSlotContainerName(req.App, req.Env, req.Branch, active)
	spec, err := s.buildAppContainerSpec(rt, req.App, req.Env, req.Branch, name, image, req.ServicePort, network, env)
	if err != nil {
		return err
	}
	spec.PortBindings = nil
	spec.Volumes = req.stationVolumes
	if !a.StopApp(name) {
		return fmt.Errorf("cannot clear Station worker candidate")
	}
	running := active != "" && rt.IsRunning(old)
	if running && (state == nil || state.CurrentImage == "" || !a.StopApp(old)) {
		return fmt.Errorf("cannot stop previous worker")
	}
	restore := func(cause error) error {
		if !a.StopApp(name) {
			return fmt.Errorf("%w, candidate stop unconfirmed", cause)
		}
		if running {
			spec.Name, spec.Image = old, state.CurrentImage
			if err := rt.RunDetached(spec); err != nil {
				return fmt.Errorf("%w, restoring previous worker: %v", cause, err)
			}
		}
		return cause
	}
	if err := rt.RunDetached(spec); err != nil {
		return restore(err)
	}
	time.Sleep(time.Second)
	stats, err := a.Stats()
	if err != nil {
		return restore(err)
	}
	stable := false
	for _, c := range stats.Containers {
		if c.App == name && c.Running && c.Restarts == 0 {
			stable = true
		}
	}
	if !stable {
		return restore(fmt.Errorf("Station worker did not remain running"))
	}
	if state != nil {
		state.ActiveSlot, state.StandbySlot, state.Mode, state.Engine = next, "", "worker", EngineStation
		state.HostPort, state.HostPortExplicit, state.DrainUntil = 0, false, 0
		if err := s.saveAppState(state); err != nil {
			return restore(err)
		}
	}
	return nil
}

// Repository configuration is not authority to mount host files or another
// project's volume. The Station CLI remains available to trusted operators
// for explicit host bind mounts.
func stationLaneVolumes(app string, env DeployEnv, branch string, raw []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, item := range raw {
		spec := strings.TrimSpace(item)
		if spec == "" {
			continue
		}
		shorthand := !strings.Contains(spec, ":")
		if shorthand {
			spec = expandAppVolume(app, string(env), branch, spec)
		}
		parts := strings.Split(spec, ":")
		if len(parts) < 2 || len(parts) > 3 || len(parts) == 3 && parts[2] != "ro" && parts[2] != "rw" {
			return nil, fmt.Errorf("Station volume requires a named source, absolute target and optional ro or rw")
		}
		source, target := parts[0], parts[1]
		if source == "" || strings.HasPrefix(source, ".") || strings.ContainsAny(source, "/\\ \t\n\r") || safe(source) != strings.ToLower(source) {
			return nil, fmt.Errorf("Station app configuration accepts named volumes only, host bind mounts require operator configuration")
		}
		if !path.IsAbs(target) || target == "/" || path.Clean(target) != target || strings.ContainsAny(target, "\x00\r\n") || strings.TrimSpace(target) != target || seen[target] {
			return nil, fmt.Errorf("invalid or duplicate Station mount target %q", target)
		}
		seen[target] = true
		if !shorthand {
			// Include the original lane identity, even where safe() would collapse branch names.
			id := sha256.Sum256([]byte(app + "\x00" + string(env) + "\x00" + branch + "\x00" + source))
			parts[0] = fmt.Sprintf("relay-volume-%x", id[:16])
		}
		out = append(out, strings.Join(parts, ":"))
	}
	return out, nil
}
