package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
)

func fastpathLane(t *testing.T) (*Server, *AppState) {
	t.Helper()
	s := newPreviewPortTestServer(t)
	_, bluePort := testEdgeVersionServer(t, "v1")
	_, greenPort := testEdgeVersionServer(t, "v2")
	runtime := s.runtime.(*mockRuntime)
	runtime.published[appSlotContainerName("demo", EnvProd, "main", "blue")] = bluePort
	runtime.published[appSlotContainerName("demo", EnvProd, "main", "green")] = greenPort
	st := &AppState{App: "demo", Env: EnvProd, Branch: "main", Engine: EngineDocker, Mode: "port", TrafficMode: "session", ActiveSlot: "blue", ServicePort: 3000}
	if err := s.saveAppState(st); err != nil {
		t.Fatal(err)
	}
	return s, st
}

func TestEdgeRouteFollowsEveryStateChangeAtOnce(t *testing.T) {
	s, st := fastpathLane(t)
	get := func() string { return testEdgeProxyRequest(t, s, nil, "/", http.MethodGet, nil).Body.String() }
	if body := get(); !strings.Contains(body, "v1") {
		t.Fatal(body)
	}
	st.ActiveSlot = "green"
	if err := s.saveAppState(st); err != nil {
		t.Fatal(err)
	}
	if body := get(); !strings.Contains(body, "v2") {
		t.Fatalf("routed by an old state: %s", body)
	}
	st.ActiveSlot = "blue"
	if err := s.saveRolloutRollback(st); err != nil {
		t.Fatal(err)
	}
	if body := get(); !strings.Contains(body, "v1") {
		t.Fatalf("rollback not followed: %s", body)
	}
	st.Stopped = true
	if err := s.saveAppState(st); err != nil {
		t.Fatal(err)
	}
	if w := testEdgeProxyRequest(t, s, nil, "/", http.MethodGet, nil); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("stopped lane served %d", w.Code)
	}
	if err := s.setSlotPort("demo", EnvProd, "main", "blue", 4321); err != nil {
		t.Fatal(err)
	}
	if route, err := s.edgeRouteFor("demo", EnvProd, "main"); err != nil || route.ports["blue"] != 4321 {
		t.Fatalf("slot port not followed: %#v %v", route, err)
	}
}

func TestEdgePresenceSurvivesRestartAfterFlush(t *testing.T) {
	s, _ := fastpathLane(t)
	cookie := testEdgeProxyRequest(t, s, nil, "/", http.MethodGet, nil).Result().Cookies()[0]
	if err := s.flushEdgePresence(); err != nil {
		t.Fatal(err)
	}
	s.forgetEdgePresence()
	rec, err := s.edgePresenceSession("demo", EnvProd, "main", presenceID(cookie))
	if err != nil || rec == nil || rec.Slot != "blue" {
		t.Fatalf("session lost: %#v %v", rec, err)
	}
	// An identifier is only valid for the lane it was issued for.
	if other, err := s.edgePresenceSession("other", EnvProd, "main", presenceID(cookie)); err != nil || other != nil {
		t.Fatalf("session crossed lanes: %#v %v", other, err)
	}
}

func TestEdgePresenceRemovesLongExpiredSessions(t *testing.T) {
	s, _ := fastpathLane(t)
	cookie := testEdgeProxyRequest(t, s, nil, "/", http.MethodGet, nil).Result().Cookies()[0]
	if err := setEdgePresenceSeen(s, time.Now().Add(-48*time.Hour).UnixMilli(), presenceID(cookie)); err != nil {
		t.Fatal(err)
	}
	s.edgePresence.pruned = time.Time{}
	testEdgeProxyRequest(t, s, nil, "/", http.MethodGet, nil)
	if err := s.flushEdgePresence(); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM edge_presence`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("%d rows left, %v", rows, err)
	}
}

type slowPortRuntime struct {
	*mockRuntime
	delay time.Duration
	calls atomic.Int32
	mu    sync.Mutex
	port  int
}

func (r *slowPortRuntime) PublishedPort(string, int) int {
	r.calls.Add(1)
	time.Sleep(r.delay)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.port
}

func TestEdgeSlotUpstreamRefreshesBesideTraffic(t *testing.T) {
	s, st := fastpathLane(t)
	slow := &slowPortRuntime{mockRuntime: s.runtime.(*mockRuntime), port: 1111}
	s.runtime = slow
	key, address := s.edgeSlotUpstream(st, "blue", 3000)
	if address != "127.0.0.1:1111" {
		t.Fatal(address)
	}
	slow.mu.Lock()
	slow.port = 2222
	slow.mu.Unlock()
	slow.delay = 100 * time.Millisecond
	expire := func(age time.Duration) {
		s.edgeSlotUpstreams.Store(key, edgeSlotEndpoint{"127.0.0.1:1111", time.Now().Add(-age)})
	}
	expire(time.Millisecond)
	started := time.Now()
	for i := 0; i < 20; i++ {
		s.edgeSlotUpstream(st, "blue", 3000)
	}
	if took := time.Since(started); took > 50*time.Millisecond {
		t.Fatalf("traffic waited %s for the lookup", took)
	}
	deadline := time.Now().Add(2 * time.Second)
	for address != "127.0.0.1:2222" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		_, address = s.edgeSlotUpstream(st, "blue", 3000)
	}
	if address != "127.0.0.1:2222" || slow.calls.Load() != 2 {
		t.Fatalf("address %s after %d lookups", address, slow.calls.Load())
	}
	// A slot forgotten during a refresh must not come back.
	expire(time.Millisecond)
	s.edgeSlotUpstream(st, "blue", 3000)
	s.forgetEdgeSlotUpstreams(key.Name)
	time.Sleep(200 * time.Millisecond)
	if _, ok := s.edgeSlotUpstreams.Load(key); ok {
		t.Fatal("a finished refresh restored a forgotten slot")
	}
	// A lane idle for longer than the bound never uses its old address.
	expire(edgeSlotUpstreamStale + time.Second)
	if _, address := s.edgeSlotUpstream(st, "blue", 3000); address != "127.0.0.1:2222" {
		t.Fatalf("idle lane used %s", address)
	}
}

func TestEdgeSessionPageKeepsAKnownLength(t *testing.T) {
	pages := map[string]string{
		"head":      "<!doctype html><HTML><HeAd lang=x><title>é</title></head><body>hi</body></html>",
		"no head":   "<p>fragment</p>",
		"short":     "<",
		"oversized": "<head " + strings.Repeat("x", 40*1024) + "><p>page</p>",
	}
	for name, page := range pages {
		body, err := io.ReadAll(&edgePresenceBody{ReadCloser: io.NopCloser(strings.NewReader(page))})
		if err != nil || len(body) != len(page)+len(edgePresenceTag) || strings.Count(string(body), edgePresenceTag) != 1 {
			t.Fatalf("%s: %d bytes from %d, %v", name, len(body), len(page), err)
		}
	}
	body, _ := io.ReadAll(&edgePresenceBody{ReadCloser: io.NopCloser(strings.NewReader(pages["head"]))})
	if !strings.Contains(string(body), "<HeAd lang=x>"+edgePresenceTag+"<title>") {
		t.Fatalf("tag misplaced: %s", body)
	}
	broken := io.MultiReader(strings.NewReader("<p>cut"), iotest.ErrReader(io.ErrUnexpectedEOF))
	if _, err := io.ReadAll(&edgePresenceBody{ReadCloser: io.NopCloser(broken)}); err != io.ErrUnexpectedEOF {
		t.Fatalf("cut page looked complete: %v", err)
	}
}

func TestSessionPreflightReachesTheApp(t *testing.T) {
	s, _ := fastpathLane(t)
	port, stop := 0, httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "https://partner.example")
		w.Header().Set("X-App-Method", r.Method)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer stop.Close()
	_, _ = fmt.Sscanf(stop.URL, "http://127.0.0.1:%d", &port)
	s.runtime.(*mockRuntime).published[appSlotContainerName("demo", EnvProd, "main", "blue")] = port
	token, err := s.edgeSessionToken("demo", EnvProd, "main")
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodOptions, "/api/edge/session-proxy", nil)
	for k, v := range map[string]string{"X-Relay-Lane-App": "demo", "X-Relay-Lane-Env": string(EnvProd), "X-Relay-Lane-Branch": "main",
		"X-Relay-Edge-Token": token, "X-Relay-Original-Uri": "/v1/me", "Origin": "https://partner.example", "Access-Control-Request-Method": "PUT"} {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	s.withCORS(http.HandlerFunc(s.handleEdgeSessionProxy))(w, r)
	if w.Code != http.StatusAccepted || w.Header().Get("X-App-Method") != http.MethodOptions || len(w.Header().Values("Access-Control-Allow-Origin")) != 1 {
		t.Fatalf("preflight answered by Relay: %d %v", w.Code, w.Header())
	}
}

func BenchmarkEdgeSessionToken(b *testing.B) {
	s := &Server{dataDir: b.TempDir()}
	token, err := s.edgeSessionToken("demo", EnvProd, "main")
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if got, err := s.edgeSessionToken("demo", EnvProd, "main"); err != nil || got != token {
				b.Error("wrong lane token")
			}
		}
	})
}

func TestEdgeTokenCacheLaneIsolation(t *testing.T) {
	s := &Server{dataDir: t.TempDir()}
	other := &Server{dataDir: t.TempDir()}
	seen := map[string]string{}
	for i := 0; i < 2*len(s.edgeTokens); i++ {
		branch := fmt.Sprintf("release-%d", i)
		token, err := s.edgeSessionToken("demo", EnvProd, branch)
		if err != nil || token == "" || seen[token] != "" {
			t.Fatalf("token reused for %s and %s: %v", branch, seen[token], err)
		}
		seen[token] = branch
	}
	for token, branch := range seen {
		if got, err := s.edgeSessionToken("demo", EnvProd, branch); err != nil || got != token {
			t.Fatal("lane token changed after eviction")
		}
		if got, err := other.edgeSessionToken("demo", EnvProd, branch); err != nil || got == token {
			t.Fatal("token reused across servers")
		}
	}
}
