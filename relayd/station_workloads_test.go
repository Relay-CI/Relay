//go:build linux || windows

package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestStationUnixHealthWithoutTCPPort(t *testing.T) {
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			t.Error(r.URL.Path)
		}
		w.Write([]byte(`{"ok":true,"features":["route-pools-v1"]}`))
	}))
	defer h.Close()
	a := stationAgent{base: h.URL, http: h.Client()}
	if !a.healthy() || !a.routePoolsSupported() {
		t.Fatal("portless daemon probe failed")
	}
}

func TestStationDirectConstraints(t *testing.T) {
	req := DeployRequest{Mode: "tcp", ServicePort: 8080, HostPort: 18080}
	if err := validateDirect(req, EngineStation, &AppState{AccessPolicy: AccessPolicyPublic}); err != nil {
		t.Fatal(err)
	}
	for _, st := range []*AppState{{AccessPolicy: "relay-login"}, {IPAllowlist: "192.0.2.1"}, {PublicHost: "app.example.org"}} {
		if validateDirect(req, EngineStation, st) == nil {
			t.Fatal("HTTP policy bypass")
		}
	}
	req.DirectProxy = &directProxySettings{ProxyProtocol: true}
	if validateDirect(req, EngineStation, nil) == nil {
		t.Fatal("unsupported proxy protocol accepted")
	}
	if err := validateDirect(DeployRequest{Mode: "worker"}, EngineStation, nil); err != nil {
		t.Fatal(err)
	}
}

func TestStationVolumesAreScopedAndValidated(t *testing.T) {
	resolve := func(branch, spec string) string {
		list, err := stationLaneVolumes("test", EnvProd, branch, []string{spec})
		if err != nil || len(list) != 1 {
			t.Fatalf("%v %v", list, err)
		}
		return list[0]
	}
	a := resolve("feature/x", "db:/data:ro")
	if a == resolve("feature-x", "db:/data:ro") || a != resolve("feature/x", "db:/data:ro") || a[len(a)-3:] != ":ro" {
		t.Fatal(a)
	}
	for _, item := range []string{"/:/host", "/var/run/docker.sock:/socket", "../abc:/data", "db:/a/../b", "data:/app:bad", "db:/"} {
		if _, err := stationLaneVolumes("app", EnvProd, "main", []string{item}); err == nil {
			t.Fatal(item)
		}
	}
}
