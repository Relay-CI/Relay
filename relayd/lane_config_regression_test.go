package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func jsonMarshalForTest(v any) (string, error) {
	raw, err := json.Marshal(v)
	return string(raw), err
}

func storedHosts(t *testing.T, s *Server, app string) string {
	t.Helper()
	st, err := s.getAppState(app, EnvProd, "main")
	if err != nil || st == nil {
		t.Fatalf("get state: %v", err)
	}
	return st.PublicHost + "|" + strings.Join(st.PublicHosts, ",")
}

func TestHostAliasesSurviveRestartAndDeploy(t *testing.T) {
	s := newPreviewPortTestServer(t)
	rt := s.runtime.(*mockRuntime)
	const app = "f4ust"
	if err := s.saveAppState(&AppState{
		App: app, Env: EnvProd, Branch: "main", Engine: EngineDocker,
		Mode: "traefik", HostPort: 3002, ServicePort: 3000, CurrentImage: "relay/f4ust:1",
		ActiveSlot: "blue", TrafficMode: "edge", TrafficSplitPercent: 100,
		PublicHost: "www.f4ust.com", PublicHosts: []string{"www.f4ust.com"},
	}); err != nil {
		t.Fatal(err)
	}
	ready := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer ready.Close()
	_, portS, _ := net.SplitHostPort(strings.TrimPrefix(ready.URL, "http://"))
	port, _ := strconv.Atoi(portS)
	for _, name := range []string{appSlotContainerName(app, EnvProd, "main", "blue"), appSlotContainerName(app, EnvProd, "main", "green"), appBaseContainerName(app, EnvProd, "main")} {
		rt.running[name] = true
		rt.published[name] = port
	}

	// Exactly what the dashboard settings page posts.
	body := `{"app":"f4ust","env":"prod","branch":"main","mode":"traefik","traffic_mode":"edge","host_port":3002,"service_port":3000,"public_host":"www.f4ust.com","public_hosts":["www.f4ust.com","f4ust.com"]}`
	w := httptest.NewRecorder()
	s.handleAppConfig(w, httptest.NewRequest(http.MethodPost, "/api/apps/config", strings.NewReader(body)))
	if w.Code != 200 {
		t.Fatalf("config save: %d %s", w.Code, w.Body.String())
	}
	const want = "www.f4ust.com|www.f4ust.com,f4ust.com"
	if got := storedHosts(t, s, app); got != want {
		t.Fatalf("after save: %s", got)
	}

	// Restart
	w = httptest.NewRecorder()
	s.handleAppRestart(w, httptest.NewRequest(http.MethodPost, "/api/apps/restart", strings.NewReader(`{"app":"f4ust","env":"prod","branch":"main"}`)))
	if w.Code != 200 {
		t.Fatalf("restart: %d %s", w.Code, w.Body.String())
	}
	if got := storedHosts(t, s, app); got != want {
		t.Fatalf("after restart: %s", got)
	}
	st, _ := s.getAppState(app, EnvProd, "main")
	if st.ActiveSlot != "green" || st.StandbySlot != "blue" {
		t.Fatalf("restart recorded stale slots: active=%s standby=%s", st.ActiveSlot, st.StandbySlot)
	}

	// Deploy-style swap followed by the success transition.
	prev, _ := s.getAppState(app, EnvProd, "main")
	req := DeployRequest{App: app, Env: EnvProd, Branch: "main", PublicHost: prev.PublicHost, Mode: prev.Mode, HostPort: prev.HostPort, ServicePort: prev.ServicePort, TrafficMode: prev.TrafficMode}
	if err := s.swapContainer(nil, req, "relay/f4ust:2", "", map[string]string{}); err != nil {
		t.Fatalf("swap: %v", err)
	}
	current, _ := s.getAppState(app, EnvProd, "main")
	next := buildSuccessfulLaneState(successfulLaneTransition{Request: req, Current: current, Previous: prev, Engine: EngineDocker, CurrentImage: "relay/f4ust:2"})
	s.constrainAppState(next)
	if err := s.saveAppState(next); err != nil {
		t.Fatal(err)
	}
	if got := storedHosts(t, s, app); got != want {
		t.Fatalf("after deploy: %s", got)
	}
	s.reconcileLaneRolloutIntents()
	if got := storedHosts(t, s, app); got != want {
		t.Fatalf("after reconcile: %s", got)
	}
}

type failingConnectRuntime struct {
	*mockRuntime
	failNetwork string
}

func (m *failingConnectRuntime) NetworkConnect(container, network string) error {
	if network == m.failNetwork {
		return fmt.Errorf("network %s not found", network)
	}
	return m.mockRuntime.NetworkConnect(container, network)
}

// An unrelated lane whose docker network is missing must not make a host save
// on another app roll back after Caddy already received the new hosts.
func TestConfigSaveKeepsHostsWhenUnrelatedLaneNetworkIsMissing(t *testing.T) {
	s := newPreviewPortTestServer(t)
	base := s.runtime.(*mockRuntime)
	s.runtime = &failingConnectRuntime{mockRuntime: base, failNetwork: appNetworkName("broken", EnvProd, "main")}
	base.running["relay-global-proxy"] = true
	for _, st := range []*AppState{
		{App: "broken", Env: EnvProd, Branch: "main", Engine: EngineDocker, Mode: "traefik", HostPort: 3050, PublicHost: "broken.example.com", PublicHosts: []string{"broken.example.com"}},
		{App: "f4ust", Env: EnvProd, Branch: "main", Engine: EngineDocker, Mode: "traefik", HostPort: 3002, ServicePort: 3000, PublicHost: "www.f4ust.com", PublicHosts: []string{"www.f4ust.com"}},
	} {
		if err := s.saveAppState(st); err != nil {
			t.Fatal(err)
		}
	}
	body := `{"app":"f4ust","env":"prod","branch":"main","public_host":"www.f4ust.com","public_hosts":["www.f4ust.com","f4ust.com"]}`
	w := httptest.NewRecorder()
	s.handleAppConfig(w, httptest.NewRequest(http.MethodPost, "/api/apps/config", strings.NewReader(body)))
	t.Logf("save: %d %s", w.Code, w.Body.String())
	if got := storedHosts(t, s, "f4ust"); got != "www.f4ust.com|www.f4ust.com,f4ust.com" {
		t.Fatalf("hosts rolled back: %s (http %d)", got, w.Code)
	}
}

func TestConfigSaveCreatesNewLane(t *testing.T) {
	s := newPreviewPortTestServer(t)
	w := httptest.NewRecorder()
	s.handleAppConfig(w, httptest.NewRequest(http.MethodPost, "/api/apps/config", strings.NewReader(`{"app":"newproj","env":"prod","branch":"main","engine":"docker","mode":"port"}`)))
	if w.Code != 200 {
		t.Fatalf("create project: %d %s", w.Code, w.Body.String())
	}
}

func TestDeployRequestRejectsUnsafePublicHost(t *testing.T) {
	s := newPreviewPortTestServer(t)
	s.queue = make(chan DeployJob, 4)
	for _, host := range []string{"evil.example.com {\n\trespond ok\n}\nvictim.example.com", "https://a.example.com", "a.example.com:8443"} {
		payload, _ := json.Marshal(map[string]any{"app": "demo", "env": "prod", "branch": "main", "source": "sync", "public_host": host})
		w := httptest.NewRecorder()
		s.handleDeploys(w, httptest.NewRequest(http.MethodPost, "/api/deploys", strings.NewReader(string(payload))))
		if w.Code != 400 {
			t.Fatalf("public_host %q accepted: %d %s", host, w.Code, w.Body.String())
		}
	}
}
