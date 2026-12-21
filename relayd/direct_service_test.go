package main

import (
	"errors"
	"os"
	"os/exec"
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

func TestSocketBoundParsesProcNet(t *testing.T) {
	// 0x23F0 = 9200. Header, loopback-only listener, then a real listener.
	udp := "  sl  local_address rem_address   st\n" +
		"   0: 0100007F:23F0 00000000:0000 07\n"
	if socketBound(udp, 9200, false) {
		t.Fatal("loopback-only UDP socket must not count")
	}
	udp += "   1: 00000000:23F0 00000000:0000 07\n"
	if !socketBound(udp, 9200, false) || socketBound(udp, 9201, false) {
		t.Fatal("expected UDP 9200 bound only")
	}
	tcp := "   0: 00000000:23F0 0A000001:9C40 01\n"
	if socketBound(tcp, 9200, true) {
		t.Fatal("an established connection is not a listener")
	}
	tcp += "   1: 00000000000000000000000000000000:23F0 00000000000000000000000000000000:0000 0A\n"
	if !socketBound(tcp, 9200, true) {
		t.Fatal("expected IPv6 any-address TCP listener")
	}
}

func TestLocalProcNetRejectsUnrelatedPID(t *testing.T) {
	// Our own PID exists locally but is not the container, which is what a
	// remote Docker host's PID looks like from relayd's machine.
	if _, ok := localProcNet(os.Getpid(), "0123456789abcdef0123456789abcdef", "udp"); ok {
		t.Fatal("must not read /proc for a PID whose cgroup does not name the container")
	}
	if _, ok := localProcNet(0, "", "udp"); ok {
		t.Fatal("missing PID must fall back to the probe container")
	}
}

func TestTurnTLSBindings(t *testing.T) {
	base := []string{"RELAY_TURN_MIN_PORT=50000", "RELAY_TURN_MAX_PORT=50009", "TURN_TLS_CERT=-----BEGIN CERTIFICATE-----", "TURN_TLS_KEY=-----BEGIN PRIVATE KEY-----"}
	req := DeployRequest{Mode: "turn", HostPort: 3478, ServicePort: 3478}
	spec := ContainerSpec{Env: append([]string{"RELAY_TURN_TLS_PORT=443"}, base...)}
	if err := directBindings(req, &spec); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(spec.PortBindings, ","); got != "3478:3478/tcp,3478:3478/udp,50000-50009:50000-50009/udp,443:5349/tcp" {
		t.Fatalf("bindings %s", got)
	}
	spec = ContainerSpec{Env: append([]string{}, base...)}
	if err := directBindings(req, &spec); err != nil || !strings.HasSuffix(strings.Join(spec.PortBindings, ","), "5349:5349/tcp") {
		t.Fatalf("default TLS port: %v %v", spec.PortBindings, err)
	}
	for _, env := range [][]string{
		{"TURN_TLS_CERT=x"},                            // key missing
		{"RELAY_TURN_TLS_PORT=80", base[2], base[3]},   // privileged and not 443
		{"RELAY_TURN_TLS_PORT=3478", base[2], base[3]}, // same as the listener
	} {
		if directBindings(req, &ContainerSpec{Env: env}) == nil {
			t.Fatalf("accepted %v", env)
		}
	}
	if directBindings(DeployRequest{Mode: "turn", HostPort: 5349, ServicePort: 5349}, &ContainerSpec{Env: base}) == nil {
		t.Fatal("listener on the internal TLS port accepted")
	}
}

func TestCoturnStartScriptParses(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	if out, err := exec.Command(sh, "-n", "-c", coturnStart).CombinedOutput(); err != nil {
		t.Fatalf("coturn start script: %v %s", err, out)
	}
}

func TestSwitchLaneModeFromHTTPToTCP(t *testing.T) {
	s := newPreviewPortTestServer(t)
	rt := &directTestRuntime{mockRuntime: mockRuntime{running: map[string]bool{}}}
	s.runtime = rt
	base := appBaseContainerName("sw", EnvProd, "main")
	rt.running[base] = true
	rt.running[appSlotContainerName("sw", EnvProd, "main", "blue")] = true
	st := &AppState{App: "sw", Branch: "main", Env: EnvProd, Mode: "traefik", Engine: EngineDocker, AccessPolicy: "public",
		CurrentImage: "img:v1", ActiveSlot: "blue", PublicHost: "sw.example.com", PublicHosts: []string{"www.sw.example.com"}}
	if err := s.saveAppState(st); err != nil {
		t.Fatal(err)
	}
	original := DeployRequest{App: "sw", Env: EnvProd, Branch: "main", Mode: "tcp", ServicePort: 9000}
	req := original
	req.PublicHost, req.ReadinessPath = st.PublicHost, "/health"

	// Without the flag the deploy is refused with a hint.
	if err := s.configureService(&req, original, nil, st, EngineDocker); err == nil || !strings.Contains(err.Error(), "--switch-mode") {
		t.Fatalf("expected switch hint, got %v", err)
	}

	original.SwitchMode = true
	req = original
	req.PublicHost, req.ReadinessPath = st.PublicHost, "/health"
	if err := s.switchLaneMode(nil, &req, original, nil, st); err != nil {
		t.Fatal(err)
	}
	if rt.running[base] {
		t.Fatal("HTTP edge container still running")
	}
	if err := s.configureService(&req, original, nil, st, EngineDocker); err != nil {
		t.Fatalf("configure after switch: %v", err)
	}
	saved, _ := s.getAppState("sw", EnvProd, "main")
	if saved.Mode != "tcp" || saved.PublicHost != "" || len(saved.PublicHosts) != 0 || saved.Stopped {
		t.Fatalf("lane not switched: %+v", saved)
	}
	if err := s.swapContainer(nil, req, "img:v2", "", nil); err != nil {
		t.Fatalf("direct rollout after switch: %v", err)
	}
}

func TestSwitchLaneModeKeepsAccessPolicy(t *testing.T) {
	s := newPreviewPortTestServer(t)
	s.runtime = &directTestRuntime{mockRuntime: mockRuntime{running: map[string]bool{}}}
	st := &AppState{App: "lk", Branch: "main", Env: EnvDev, Mode: "port", Engine: EngineDocker, AccessPolicy: AccessPolicyRelayLogin, CurrentImage: "img"}
	if err := s.saveAppState(st); err != nil {
		t.Fatal(err)
	}
	original := DeployRequest{App: "lk", Env: EnvDev, Branch: "main", Mode: "udp", ServicePort: 9200, SwitchMode: true}
	req := original
	if err := s.switchLaneMode(nil, &req, original, nil, st); err != nil {
		t.Fatal(err)
	}
	if err := s.configureService(&req, original, nil, st, EngineDocker); err == nil || !strings.Contains(err.Error(), "public") {
		t.Fatalf("switching must not bypass the access policy: %v", err)
	}
}
