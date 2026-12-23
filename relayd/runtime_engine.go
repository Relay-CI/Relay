package main

import (
	"fmt"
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

// checkImageEngine rejects an image Relay built for the other engine. Docker
// tags ("relay/app:...") and Station snapshots ("relay__app__...") live in
// separate stores, so the wrong engine would try to pull it from a registry.
// Images Relay did not build are left to the engine to resolve.
func checkImageEngine(engine, image string) error {
	image = strings.TrimSpace(image)
	builtFor := ""
	switch {
	case strings.HasPrefix(image, "relay/"):
		builtFor = EngineDocker
	case strings.HasPrefix(image, "relay__"):
		builtFor = EngineStation
	}
	engine = firstNonEmptyEngine(engine)
	if builtFor == "" || builtFor == engine {
		return nil
	}
	return fmt.Errorf("image %s was built for %s and cannot run on %s; deploy the lane again to build it for %s", image, builtFor, engine, engine)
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

// laneImages returns every image a lane runs or can roll back to. A non-empty
// app leaves out that lane, or the whole app when env is empty.
func (s *Server) laneImages(app, env, branch string) map[string]struct{} {
	images := map[string]struct{}{}
	rows, err := s.db.Query(`SELECT COALESCE(current_image,''), COALESCE(previous_image,'') FROM app_state
		WHERE NOT (? != '' AND app=? AND (?='' OR (env=? AND branch=?)))`, app, app, env, env, branch)
	if err != nil {
		return images
	}
	defer rows.Close()
	for rows.Next() {
		var current, previous string
		if rows.Scan(&current, &previous) == nil {
			for _, image := range []string{current, previous} {
				if image = strings.TrimSpace(image); image != "" {
					images[image] = struct{}{}
				}
			}
		}
	}
	return images
}

func (s *Server) pruneRuntimeArtifacts(engine string, app string, env DeployEnv, branch string, keep ...string) error {
	for image := range s.laneImages("", "", "") {
		keep = append(keep, image) // another lane may run it after a promotion
	}
	if firstNonEmptyEngine(engine) == EngineStation {
		return pruneStationSnapshots(app, env, branch, keep...)
	}
	return s.pruneAppImages(app, env, branch, keep...)
}

// laneContainerState describes a slot container on the engine that runs it.
func (s *Server) laneContainerState(engine, name string) *DockerContainerState {
	if firstNonEmptyEngine(engine) != EngineStation {
		return dockerInspectState(name)
	}
	runtime := s.runtimeForEngine(engine)
	if !runtime.ContainerExists(name) {
		return nil
	}
	if runtime.IsRunning(name) {
		return &DockerContainerState{Running: true, Status: "running"}
	}
	return &DockerContainerState{Status: "exited"}
}
