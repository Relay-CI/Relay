package main

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

type proxyTestRuntime struct {
	mockRuntime
	specs   map[string]ContainerSpec
	failApp bool
}

func (r *proxyTestRuntime) RunDetached(s ContainerSpec) error {
	r.specs[s.Name] = s
	r.running[s.Name] = true
	return nil
}
func (r *proxyTestRuntime) Remove(name string) {
	r.events = append(r.events, "remove:"+name)
	delete(r.running, name)
	delete(r.specs, name)
}
func (r *proxyTestRuntime) stopDirect(name string) error {
	r.events = append(r.events, "stop:"+name)
	r.running[name] = false
	return nil
}
func (r *proxyTestRuntime) startDirect(name string) error { r.running[name] = true; return nil }
func (r *proxyTestRuntime) readyDirect(name, _ string, _ int, _ time.Duration) error {
	if r.failApp && !strings.HasSuffix(name, "__l4") {
		return errors.New("not ready")
	}
	return nil
}
func (r *proxyTestRuntime) reloads() int {
	n := 0
	for _, e := range r.events {
		if strings.HasSuffix(e, "nginx -s reload") {
			n++
		}
	}
	return n
}

func newProxyLane(t *testing.T, mode string) (*Server, *proxyTestRuntime, DeployRequest) {
	t.Helper()
	s := newPreviewPortTestServer(t)
	rt := &proxyTestRuntime{mockRuntime: mockRuntime{running: map[string]bool{}}, specs: map[string]ContainerSpec{}}
	s.runtime = rt
	if err := s.saveAppState(&AppState{App: "game", Branch: "main", Env: EnvProd, Mode: mode, Engine: EngineDocker, AccessPolicy: "public"}); err != nil {
		t.Fatal(err)
	}
	req := DeployRequest{App: "game", Env: EnvProd, Branch: "main", Mode: mode, ServicePort: 9000, HostPort: 9100,
		DirectProxy: &directProxySettings{Enabled: true, DrainSeconds: 0}}
	return s, rt, req
}

func TestZeroDowntimeHandoffKeepsOldReleaseUntilSwitched(t *testing.T) {
	s, rt, req := newProxyLane(t, "tcp+udp")
	proxy := directProxyContainerName("game", EnvProd, "main")
	blue := appSlotContainerName("game", EnvProd, "main", "blue")
	green := appSlotContainerName("game", EnvProd, "main", "green")

	if err := s.swapContainer(nil, req, "v1", "", nil); err != nil {
		t.Fatal(err)
	}
	app := rt.specs[blue]
	if len(app.PortBindings) != 0 || !rt.running[proxy] {
		t.Fatalf("app must not publish ports itself: %v, proxy running %v", app.PortBindings, rt.running[proxy])
	}
	if got := strings.Join(rt.specs[proxy].PortBindings, ","); got != "9100:9100/tcp,9100:9100/udp" {
		t.Fatalf("proxy bindings %s", got)
	}
	conf, _ := os.ReadFile(s.directProxyConfigPath("game", EnvProd, "main"))
	if !strings.Contains(string(conf), "proxy_pass "+blue+":9000;") || !strings.Contains(string(conf), "listen 9100 udp;") {
		t.Fatalf("config:\n%s", conf)
	}

	// A normal deploy reloads nginx and never stops anything.
	if err := s.swapContainer(nil, req, "v2", "", nil); err != nil {
		t.Fatal(err)
	}
	conf, _ = os.ReadFile(s.directProxyConfigPath("game", EnvProd, "main"))
	if rt.reloads() != 1 || !strings.Contains(string(conf), "proxy_pass "+green+":9000;") {
		t.Fatalf("expected one reload to green, events %v\n%s", rt.events, conf)
	}
	for _, e := range rt.events {
		if strings.HasPrefix(e, "stop:") {
			t.Fatalf("handoff stopped a container: %v", rt.events)
		}
	}

	// A failed release leaves the proxy and the running release alone.
	rt.failApp = true
	if err := s.swapContainer(nil, req, "v3", "", nil); err == nil {
		t.Fatal("expected readiness failure")
	}
	conf, _ = os.ReadFile(s.directProxyConfigPath("game", EnvProd, "main"))
	if rt.reloads() != 1 || !rt.running[green] || !strings.Contains(string(conf), green) {
		t.Fatalf("failed release disturbed traffic: %v", rt.events)
	}
	saved := s.getDirectProxy("game", EnvProd, "main")
	if !saved.Enabled {
		t.Fatal("proxy setting not saved for restarts")
	}
}

func TestZeroDowntimeAdoptsExistingDirectLane(t *testing.T) {
	s, rt, req := newProxyLane(t, "tcp")
	plain := req
	plain.DirectProxy = &directProxySettings{DrainSeconds: 60}
	if err := s.swapContainer(nil, plain, "v1", "", nil); err != nil {
		t.Fatal(err)
	}
	blue := appSlotContainerName("game", EnvProd, "main", "blue")
	if got := strings.Join(rt.specs[blue].PortBindings, ","); got != "9100:9000/tcp" {
		t.Fatalf("plain direct bindings %s", got)
	}
	if err := s.swapContainer(nil, req, "v2", "", nil); err != nil {
		t.Fatal(err)
	}
	if rt.running[blue] || !rt.running[directProxyContainerName("game", EnvProd, "main")] {
		t.Fatalf("old release should stop and hand its port to the proxy: %v", rt.running)
	}

	// Turning the proxy off gives the port back to the app container.
	if err := s.swapContainer(nil, plain, "v3", "", nil); err != nil {
		t.Fatal(err)
	}
	if rt.running[directProxyContainerName("game", EnvProd, "main")] {
		t.Fatal("proxy left running after zero_downtime was turned off")
	}
	if got := strings.Join(rt.specs[blue].PortBindings, ","); got != "9100:9000/tcp" {
		t.Fatalf("app did not take the port back: %s", got)
	}
}

func TestZeroDowntimeReplacesProxyWhenPortChanges(t *testing.T) {
	s, rt, req := newProxyLane(t, "tcp")
	if err := s.swapContainer(nil, req, "v1", "", nil); err != nil {
		t.Fatal(err)
	}
	req.HostPort = 9200
	if err := s.swapContainer(nil, req, "v2", "", nil); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(rt.specs[directProxyContainerName("game", EnvProd, "main")].PortBindings, ","); got != "9200:9200/tcp" {
		t.Fatalf("proxy still publishes the old port: %s", got)
	}
}

func TestDirectProxyConfigAndValidation(t *testing.T) {
	conf := directProxyConfig("tcp+udp", 9100, "app", 9000, directProxySettings{Enabled: true, ProxyProtocol: true, DrainSeconds: 45})
	if !strings.Contains(conf, "worker_shutdown_timeout 45s;") || strings.Count(conf, "proxy_protocol on;") != 1 {
		t.Fatalf("config:\n%s", conf)
	}
	udpBlock := conf[strings.Index(conf, "listen 9100 udp;"):]
	if strings.Contains(udpBlock, "proxy_protocol") {
		t.Fatal("PROXY protocol must only apply to the TCP listener")
	}
	for _, c := range []struct {
		cfg  RelayConfig
		mode string
	}{
		{RelayConfig{ZeroDowntime: true}, "turn"},
		{RelayConfig{ZeroDowntime: true}, "worker"},
		{RelayConfig{ProxyProtocol: true}, "tcp"},
		{RelayConfig{ZeroDowntime: true, ProxyProtocol: true}, "udp"},
		{RelayConfig{ZeroDowntime: true, DrainSeconds: 7200}, "tcp"},
	} {
		if _, err := directProxyFromConfig(&c.cfg, c.mode); err == nil {
			t.Fatalf("accepted %+v for %s", c.cfg, c.mode)
		}
	}
	p, err := directProxyFromConfig(&RelayConfig{ZeroDowntime: true}, "udp")
	if err != nil || p.DrainSeconds != defaultDirectDrainSeconds {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestZeroDowntimeKeepsOldReleaseDuringDrain(t *testing.T) {
	s, rt, req := newProxyLane(t, "tcp")
	req.DirectProxy = &directProxySettings{Enabled: true, DrainSeconds: 3600}
	if err := s.swapContainer(nil, req, "v1", "", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.swapContainer(nil, req, "v2", "", nil); err != nil {
		t.Fatal(err)
	}
	if !rt.running[appSlotContainerName("game", EnvProd, "main", "blue")] {
		t.Fatal("old release removed before its connections drained")
	}
}
