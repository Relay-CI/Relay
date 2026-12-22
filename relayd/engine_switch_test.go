package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func postLane(h http.HandlerFunc, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
	return w
}

// A recreated proxy is probed while the lane lock is held. In session mode "/"
// is served by relayd under that same lock, so the probe must not use it.
func TestSessionProxyStartDoesNotWaitOnItsOwnLaneLock(t *testing.T) {
	s := newPreviewPortTestServer(t)
	rt := s.runtime.(*mockRuntime)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/__relay/health" {
			return
		}
		lock := s.edgeProxyLock("queue", EnvProd, "main")
		lock.Lock()
		defer lock.Unlock()
	}))
	defer proxy.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(proxy.URL, "http://"))
	name := appBaseContainerName("queue", EnvProd, "main")
	rt.running[name] = true
	rt.published[name], _ = strconv.Atoi(port)

	started := time.Now()
	if err := s.ensureEdgeProxy(nil, "queue", EnvProd, "main", "net", "green", "", 3000, 3000, "port", "session", "", 100, true); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("proxy readiness took %s", took)
	}
}

func TestEngineSwitchNeedsAnImageForThatEngine(t *testing.T) {
	const lane = `"app":"queue","env":"prod","branch":"main"`
	save := func(s *Server, engine, image string, stopped bool) {
		t.Helper()
		if err := s.saveAppState(&AppState{App: "queue", Env: EnvProd, Branch: "main", Engine: engine, CurrentImage: image, PreviousImage: image, Mode: "port", HostPort: 3000, ServicePort: 3000, Stopped: stopped}); err != nil {
			t.Fatal(err)
		}
	}
	engineOf := func(s *Server) string {
		st, err := s.getAppState("queue", EnvProd, "main")
		if err != nil {
			t.Fatal(err)
		}
		return st.Engine
	}
	s := newPreviewPortTestServer(t)
	dockerImage, snapshot := "relay/queue:prod-main-1", stationSnapshotName("queue", EnvProd, "main", "1")

	save(s, EngineDocker, dockerImage, false)
	if w := postLane(s.handleAppConfig, `{`+lane+`,"engine":"station"}`); w.Code != 409 || engineOf(s) != EngineDocker {
		t.Fatalf("live switch: %d %s engine=%s", w.Code, w.Body, engineOf(s))
	}
	save(s, EngineDocker, dockerImage, true)
	if w := postLane(s.handleAppConfig, `{`+lane+`,"engine":"station"}`); w.Code != 200 || engineOf(s) != EngineStation {
		t.Fatalf("stopped switch: %d %s", w.Code, w.Body)
	}
	for _, tc := range []struct{ engine, image string }{{EngineStation, dockerImage}, {EngineDocker, snapshot}} {
		save(s, tc.engine, tc.image, false)
		for _, h := range []http.HandlerFunc{s.handleAppStart, s.handleAppRestart} {
			if w := postLane(h, `{`+lane+`}`); w.Code != 409 || !strings.Contains(w.Body.String(), "deploy the lane again") {
				t.Fatalf("%s with %s: %d %s", tc.engine, tc.image, w.Code, w.Body)
			}
		}
		if _, err := s.enqueueRollbackForLane(RollbackRequest{App: "queue", Env: EnvProd, Branch: "main"}, "a", "rollback"); err == nil {
			t.Fatalf("rollback accepted %s on %s", tc.image, tc.engine)
		}
	}
	// A lane already saved as Station while still holding its Docker image.
	save(s, EngineStation, dockerImage, false)
	if w := postLane(s.handleAppConfig, `{`+lane+`,"engine":"docker"}`); w.Code != 200 || engineOf(s) != EngineDocker {
		t.Fatalf("switch back: %d %s", w.Code, w.Body)
	}
}
