package main

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// lifecycleRuntime tracks which containers exist, unlike mockRuntime.
type lifecycleRuntime struct {
	*mockRuntime
	specs  []ContainerSpec
	images []string
	fail   func(ContainerSpec) error
	port   int
}

func (m *lifecycleRuntime) RunDetached(spec ContainerSpec) error {
	m.specs = append(m.specs, spec)
	if m.fail != nil {
		if err := m.fail(spec); err != nil {
			return err
		}
	}
	m.running[spec.Name], m.published[spec.Name] = true, m.port
	return nil
}
func (m *lifecycleRuntime) Remove(name string) {
	m.mockRuntime.Remove(name)
	delete(m.running, name)
}
func (m *lifecycleRuntime) ListImages(string) ([]string, error) { return m.images, nil }
func (m *lifecycleRuntime) RemoveImage(ref string) {
	m.images = slices.DeleteFunc(m.images, func(s string) bool { return s == ref })
}

func lifecycleServer(t *testing.T) (*Server, *lifecycleRuntime) {
	t.Helper()
	ready := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(ready.Close)
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(ready.URL, "http://"))
	s := newPreviewPortTestServer(t)
	rt := &lifecycleRuntime{mockRuntime: s.runtime.(*mockRuntime)}
	rt.port, _ = strconv.Atoi(port)
	s.runtime = rt
	return s, rt
}

func liveLane(t *testing.T, s *Server, rt *lifecycleRuntime, st AppState) {
	t.Helper()
	st.App, st.Env, st.Branch, st.Engine = "demo", EnvProd, "main", EngineDocker
	st.Mode, st.HostPort, st.ServicePort = "port", rt.port, 3000
	st.TrafficSplitPercent = 100
	if st.TrafficMode == "" {
		st.TrafficMode = "edge"
	}
	if err := s.saveAppState(&st); err != nil {
		t.Fatal(err)
	}
	if !st.Stopped {
		for _, name := range []string{appBaseContainerName("demo", EnvProd, "main"), appSlotContainerName("demo", EnvProd, "main", st.ActiveSlot)} {
			rt.running[name], rt.published[name] = true, rt.port
		}
	}
}

func demoState(t *testing.T, s *Server) *AppState {
	t.Helper()
	st, err := s.getAppState("demo", EnvProd, "main")
	if err != nil {
		t.Fatal(err)
	}
	return st
}

const demoLane = `{"app":"demo","env":"prod","branch":"main"}`

func TestZeroDrainDoesNotDeadlockRollout(t *testing.T) {
	t.Setenv("RELAY_ROLLOUT_DRAIN_SECONDS", "0")
	s, rt := lifecycleServer(t)
	liveLane(t, s, rt, AppState{ActiveSlot: "blue", CurrentImage: "relay/demo:1"})
	done := make(chan error, 1)
	go func() {
		done <- s.swapContainer(nil, DeployRequest{App: "demo", Env: EnvProd, Branch: "main", Mode: "port", HostPort: rt.port, HostPortExplicit: true, ServicePort: 3000, TrafficMode: "edge"}, "relay/demo:2", "", nil)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("rollout deadlocked on its own lane lock")
	}
	// Let the background drain finish before the test database closes.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		// The test database has no busy timeout, so a read can meet a write.
		if st, err := s.getAppState("demo", EnvProd, "main"); err == nil && st.StandbySlot == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("old slot was never retired")
		}
	}
}

func TestLifecycleRequestsRefuseBusyLane(t *testing.T) {
	s, rt := lifecycleServer(t)
	liveLane(t, s, rt, AppState{ActiveSlot: "blue", CurrentImage: "relay/demo:1"})
	release, _ := s.claimLane("demo", EnvProd, "main")
	for _, h := range []http.HandlerFunc{s.handleAppStart, s.handleAppStop, s.handleAppRestart} {
		if w := postLane(h, demoLane); w.Code != 409 {
			t.Fatalf("busy lane: %d %s", w.Code, w.Body)
		}
	}
	release()
	if w := postLane(s.handleAppStop, demoLane); w.Code != 200 {
		t.Fatalf("stop after release: %d %s", w.Code, w.Body)
	}
}

func TestStopEndsDrainAndStartDoesNotRecreateIt(t *testing.T) {
	s, rt := lifecycleServer(t)
	liveLane(t, s, rt, AppState{ActiveSlot: "blue", StandbySlot: "green", DrainUntil: time.Now().Add(time.Hour).UnixMilli(), TrafficMode: "session", CurrentImage: "relay/demo:1"})
	if w := postLane(s.handleAppStop, demoLane); w.Code != 200 {
		t.Fatal(w.Body)
	}
	s.retireStandbySlot("demo", EnvProd, "main", "blue", "green", 3000, rt.port, "port", "session", "")
	if st := demoState(t, s); !st.Stopped || st.StandbySlot != "" || rt.running[appBaseContainerName("demo", EnvProd, "main")] {
		t.Fatalf("drain survived stop: %+v", st)
	}
	if w := postLane(s.handleAppStart, demoLane); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if st := demoState(t, s); st.Stopped || st.StandbySlot != "" {
		t.Fatalf("start recorded a removed slot as standby: %+v", st)
	}
}

func TestFailedProxyReplacementKeepsPreviousRoute(t *testing.T) {
	s, rt := lifecycleServer(t)
	liveLane(t, s, rt, AppState{ActiveSlot: "blue", CurrentImage: "relay/demo:1"})
	proxy := appBaseContainerName("demo", EnvProd, "main")
	path := s.edgeProxyConfigPath("demo", EnvProd, "main")
	if err := os.WriteFile(path, []byte("previous"), 0644); err != nil {
		t.Fatal(err)
	}
	failed := false
	rt.fail = func(spec ContainerSpec) error {
		if spec.Name == proxy && !failed {
			failed = true
			return errors.New("bind failed")
		}
		return nil
	}
	err := s.ensureEdgeProxy(nil, "demo", EnvProd, "main", "net", "green", "", 3000, rt.port, "port", "edge", "", 100, true)
	got, _ := os.ReadFile(path)
	if err == nil || !rt.running[proxy] || string(got) != "previous" {
		t.Fatalf("err=%v running=%v config=%q", err, rt.running[proxy], got)
	}

	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	rt.events = nil
	if err := s.ensureEdgeProxy(nil, "demo", EnvProd, "main", "net", "green", "", 3000, busy.Addr().(*net.TCPAddr).Port, "port", "edge", "", 100, true); err == nil || len(rt.events) != 0 {
		t.Fatalf("busy port replaced the live proxy: err=%v events=%v", err, rt.events)
	}
}

func TestConfigVolumesReachTheFirstRollout(t *testing.T) {
	s, rt := lifecycleServer(t)
	liveLane(t, s, rt, AppState{ActiveSlot: "blue", CurrentImage: "relay/demo:1"})
	if err := s.runSlotContainer(nil, "demo", EnvProd, "main", "green", "relay/demo:2", 3000, "net", nil, "/data"); err != nil {
		t.Fatal(err)
	}
	if v := rt.specs[0].Volumes; len(v) != 1 || !strings.HasSuffix(v[0], ":/data") {
		t.Fatalf("volumes = %v", v)
	}
}

func TestRollbackForgetsTheReplacedBuildHash(t *testing.T) {
	current := &AppState{App: "demo", Env: EnvProd, Branch: "main", CurrentImage: "relay/demo:b", RepoHash: "hash-b"}
	for image, want := range map[string]string{"relay/demo:a": "", "relay/demo:b": "hash-b"} {
		if got := buildRollbackLaneState(rollbackLaneTransition{Request: DeployRequest{App: "demo", Env: EnvProd, Branch: "main"}, Current: current, Engine: EngineDocker, CurrentImage: image}).RepoHash; got != want {
			t.Errorf("%s: hash %q, want %q", image, got, want)
		}
	}
}

func TestPruneKeepsImagesOtherLanesNeed(t *testing.T) {
	s, rt := lifecycleServer(t)
	liveLane(t, s, rt, AppState{ActiveSlot: "blue", CurrentImage: "relay/demo:prod-main-new", PreviousImage: "relay/demo:staging-main-promoted"})
	rt.images = []string{"relay/demo:prod-main-new", "relay/demo:prod-main-old", "relay/demo:prod-main-v2-x", "relay/demo:staging-main-promoted", "relay/demo:staging-main-old"}
	for _, env := range []DeployEnv{EnvProd, EnvStaging} {
		if err := s.pruneRuntimeArtifacts(EngineDocker, "demo", env, "main"); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"relay/demo:prod-main-new", "relay/demo:prod-main-v2-x", "relay/demo:staging-main-promoted"}; !slices.Equal(rt.images, want) {
		t.Fatalf("images = %v", rt.images)
	}
	if got := s.laneImages("demo", "prod", "main"); len(got) != 0 {
		t.Fatalf("excluded lane still listed: %v", got)
	}
}

func TestSelectAgedImages(t *testing.T) {
	now := time.Now()
	old := now.AddDate(0, 0, -30)
	images := []dockerImageInfo{
		{ID: "a", Created: old, RepoTags: []string{"relay/demo:rollback"}},
		{ID: "b", Created: old, RepoTags: []string{"postgres:16"}},
		{ID: "c", Created: now, RepoTags: []string{"node:new"}},
		{ID: "d", Created: old, RepoTags: []string{"node:old"}},
	}
	got := selectAgedImages(images, map[string]struct{}{"b": {}}, map[string]struct{}{"relay/demo:rollback": {}}, now.AddDate(0, 0, -14))
	if !slices.Equal(got, []string{"node:old"}) {
		t.Fatalf("got %v", got)
	}
}
