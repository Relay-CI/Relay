package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type directTestRuntime struct {
	mockRuntime
	spec ContainerSpec
	fail bool
}

func (r *directTestRuntime) RunDetached(s ContainerSpec) error {
	r.spec = s
	r.running[s.Name] = true
	return nil
}
func (r *directTestRuntime) Remove(name string)            { delete(r.running, name) }
func (r *directTestRuntime) stopDirect(name string) error  { r.running[name] = false; return nil }
func (r *directTestRuntime) startDirect(name string) error { r.running[name] = true; return nil }
func (r *directTestRuntime) readyDirect(name, mode string, port int, timeout time.Duration) error {
	if r.fail {
		return errors.New("failed probe")
	}
	return nil
}

func TestDirectSwapRecovery(t *testing.T) {
	s := newPreviewPortTestServer(t)
	rt := &directTestRuntime{mockRuntime: mockRuntime{running: map[string]bool{}}}
	s.runtime = rt
	st := &AppState{App: "raw", Branch: "main", Env: EnvProd, Mode: "port", Engine: EngineDocker, AccessPolicy: "public"}
	if err := s.saveAppState(st); err != nil {
		t.Fatal(err)
	}
	req := DeployRequest{App: "raw", Env: EnvProd, Branch: "main", Mode: "tcp", ServicePort: 9000, HostPort: 9100}
	swap := func(image string) error { return s.swapContainer(nil, req, image, "", nil) }
	if err := swap("v1"); err != nil {
		t.Fatal(err)
	}
	first := rt.spec.Name
	if !rt.running[first] || strings.Join(rt.spec.PortBindings, ",") != "9100:9000/tcp" || !rt.spec.NoNewPrivileges {
		t.Fatalf("unexpected container %#v", rt.spec)
	}
	rt.fail = true
	if swap("v2") == nil || !rt.running[first] || len(rt.running) != 1 {
		t.Fatalf("failed to restore original: %v", rt.running)
	}
	rt.fail = false
	if err := swap("v3"); err != nil {
		t.Fatal(err)
	}
	if rt.running[first] || !rt.running[rt.spec.Name] {
		t.Fatal(rt.running)
	}
	saved, err := s.getAppState("raw", EnvProd, "main")
	if err != nil || saved.Mode != "tcp" || saved.ActiveSlot != "green" || saved.HostPort != 9100 {
		t.Fatalf("state %v %v", saved, err)
	}
}

func TestDirectBindings(t *testing.T) {
	for mode, want := range map[string]string{"worker": "", "tcp": "3478:3478/tcp", "udp": "3478:3478/udp", "tcp+udp": "3478:3478/tcp,3478:3478/udp", "turn": "3478:3478/tcp,3478:3478/udp,50000-50009:50000-50009/udp"} {
		spec := ContainerSpec{PortBindings: []string{"127.0.0.1::3000"}, Env: []string{"PORT=123", "RELAY_TURN_MIN_PORT=50000", "RELAY_TURN_MAX_PORT=50009"}}
		req := DeployRequest{Mode: mode, HostPort: 3478, ServicePort: 3478}
		if err := directBindings(req, &spec); err != nil || strings.Join(spec.PortBindings, ",") != want {
			t.Fatalf("%s: %v %v", mode, spec.PortBindings, err)
		}
		if strings.Contains(strings.Join(spec.Env, " "), "PORT=123") {
			t.Fatal("stale listener")
		}
	}
	if directBindings(DeployRequest{Mode: "turn"}, &ContainerSpec{Env: []string{"RELAY_TURN_MIN_PORT=1"}}) == nil {
		t.Fatal("bad range accepted")
	}
}

func TestDirectConfig(t *testing.T) {
	s := newPreviewPortTestServer(t)
	req := DeployRequest{Mode: "port", ServicePort: 3000, HostPort: 3000}
	st := &AppState{AccessPolicy: "public"}
	if err := s.configureService(&req, DeployRequest{}, &RelayConfig{Protocol: "turn"}, st, EngineDocker); err != nil || req.HostPort != 3478 || req.ServicePort != 3478 || req.Mode != "turn" {
		t.Fatal(req, err)
	}
	if validateDirect(req, EngineStation, st) == nil {
		t.Fatal("station accepted")
	}
	st.AccessPolicy = "relay-login"
	if validateDirect(req, EngineDocker, st) == nil {
		t.Fatal("private lane exposed")
	}
	st.AccessPolicy = "public"
	req.ReadinessPath = "/health"
	if validateDirect(req, EngineDocker, st) == nil {
		t.Fatal("HTTP readiness accepted")
	}
}

func TestCoturnPlan(t *testing.T) {
	dir := t.TempDir()
	cfg := &RelayConfig{Kind: "coturn", Protocol: "turn"}
	bp, _ := chooseBuildpack(dir, defaultBuildpacks(), cfg)
	plan, err := bp.Plan(DeployRequest{Mode: "turn"}, dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.WriteDockerfile(dir); err != nil {
		t.Fatal(err)
	}
	df, err := os.ReadFile(filepath.Join(dir, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--use-auth-secret", "TURN_SECRET:?", "--min-port=", "--max-port=", "USER 65532", "--no-cli", "--external-ip="} {
		if !strings.Contains(string(df), want) {
			t.Error(want)
		}
	}
}
