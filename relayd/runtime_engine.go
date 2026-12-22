package main

import (
	"os"
	"strings"
)

const (
	EngineDocker  = "docker"
	EngineStation = "station"
)

// ─── engine normalization ─────────────────────────────────────────────────────

func normalizeEngine(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "":
		return EngineDocker
	case EngineDocker:
		return EngineDocker
	case EngineStation, "vessel":
		return EngineStation
	default:
		return ""
	}
}

// firstNonEmptyEngine returns the first recognizable engine name in values,
// falling back to detectDefaultEngine() when none is set.
func firstNonEmptyEngine(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			continue
		}
		if normalized := normalizeEngine(value); normalized != "" {
			return normalized
		}
	}
	return detectDefaultEngine()
}

// detectDefaultEngine returns the default engine when none is configured.
//
// Relay defaults to Docker until the Station runtime is stable enough to be the
// recommended production path.
func detectDefaultEngine() string {
	if normalizeEngine(os.Getenv("RELAY_DEFAULT_ENGINE")) == EngineStation {
		return EngineStation
	}
	return EngineDocker
}

func (s *Server) runtimeForEngine(engine string) ContainerRuntime {
	if firstNonEmptyEngine(engine) == EngineStation && s.stationRuntime != nil {
		return s.stationRuntime
	}
	return s.runtime
}

func (s *Server) stopDockerAppLane(app string, env DeployEnv, branch string) {
	s.stopLaneVariants(app, env, branch, false)
	s.runtime.Remove(appBaseContainerName(app, env, branch))
	s.runtime.Remove(directProxyContainerName(app, env, branch))
	s.removeSlotContainers(s.runtime, app, env, branch, "blue")
	s.removeSlotContainers(s.runtime, app, env, branch, "green")
}

func (s *Server) stopLaneServices(app string, env DeployEnv, branch string) {
	if running, err := s.getProjectServices(app, string(env), branch); err == nil {
		for _, svc := range running {
			s.stopProjectServiceRuntime(app, string(env), branch, svc.Name)
		}
	}
}

func constrainDeployRequestForEngine(engine string, req *DeployRequest) {
	engine = firstNonEmptyEngine(engine)
	if req.TrafficMode == "" {
		req.TrafficMode = "edge"
	}
	if req.Mode == "" {
		if req.PublicHost != "" {
			req.Mode = "traefik"
		} else {
			req.Mode = "port"
		}
	}
}

func constrainAppStateForEngine(st *AppState) {
	if st == nil {
		return
	}
	st.Engine = firstNonEmptyEngine(st.Engine)
	if st.Mode == "" {
		if strings.TrimSpace(st.PublicHost) != "" {
			st.Mode = "traefik"
		} else {
			st.Mode = "port"
		}
	}
	st.TrafficMode = firstNonEmpty(normalizeTrafficMode(st.TrafficMode), "edge")
}

func (s *Server) pruneRuntimeArtifacts(engine string, app string, env DeployEnv, branch string, keep ...string) error {
	if firstNonEmptyEngine(engine) == EngineStation {
		return pruneStationSnapshots(app, env, branch, keep...)
	}
	return s.pruneAppImages(app, env, branch, keep...)
}
