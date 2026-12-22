package main

import (
	"database/sql"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func setServerConfig(t *testing.T, s *Server, key, value string) {
	t.Helper()
	if _, err := s.db.Exec(`INSERT OR REPLACE INTO server_config(key, value) VALUES(?,?)`, key, value); err != nil {
		t.Fatal(err)
	}
}

// readinessProbe serves an app that reports every request it receives.
func readinessProbe(t *testing.T, seen func(*http.Request)) int {
	t.Helper()
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		seen(r)
	}))
	t.Cleanup(srv.Close)
	_, raw, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	port, _ := strconv.Atoi(raw)
	return port
}

func edgeConfig(t *testing.T, s *Server) string {
	t.Helper()
	raw, err := os.ReadFile(s.edgeProxyConfigPath("demo", EnvProd, "main"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// A port saved in settings belongs to the next release. The running slot and
// the one that drains beside it keep the port they were started on.
func TestServicePortChangeKeepsLiveSlotsRouted(t *testing.T) {
	s, rt := lifecycleServer(t)
	setServerConfig(t, s, "rollout_drain_seconds", "3600")
	liveLane(t, s, rt, AppState{ActiveSlot: "blue", CurrentImage: "relay/demo:1"})
	if err := s.setSlotPort("demo", EnvProd, "main", "blue", 3000); err != nil {
		t.Fatal(err)
	}
	if w := postLane(s.handleAppConfig, `{"app":"demo","env":"prod","branch":"main","service_port":8080}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if conf := edgeConfig(t, s); strings.Contains(conf, ":8080") || !strings.Contains(conf, "demo__prod__main__blue:3000") {
		t.Fatalf("saved port rerouted the live slot:\n%s", conf)
	}
	if err := s.runContainer(nil, "demo", EnvProd, "main", "relay/demo:2", 8080, rt.port, false, "port", "edge", "", "", nil); err != nil {
		t.Fatal(err)
	}
	conf := edgeConfig(t, s)
	if !strings.Contains(conf, "green-pool:8080") || !strings.Contains(conf, "blue:3000") || strings.Contains(conf, "blue:8080") {
		t.Fatalf("slots do not keep their own ports:\n%s", conf)
	}
}

func TestSlotPortMigrationPinsRunningLanes(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	all := sqliteSchemaMigrations
	defer func() { sqliteSchemaMigrations = all }()
	sqliteSchemaMigrations = all[:13]
	if err := migrateDB(db); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO app_state(app,env,branch,service_port,active_slot) VALUES('demo','prod','main',4100,'blue')`,
		`INSERT INTO lane_topology(app,env,branch,replicas) VALUES('demo','prod','main',3)`,
		`INSERT INTO app_state(app,env,branch,service_port,active_slot) VALUES('other','prod','main',4200,'green')`,
		`INSERT INTO station_database_credentials(volume,credentials) VALUES('v','enc:x')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	sqliteSchemaMigrations = all
	if err := migrateDB(db); err != nil {
		t.Fatal(err)
	}
	s := &Server{db: db}
	if p := s.slotPort("demo", EnvProd, "main", "blue", 9999); p != 4100 {
		t.Fatalf("demo port %d", p)
	}
	if p := s.slotPort("other", EnvProd, "main", "green", 9999); p != 4200 {
		t.Fatalf("other port %d", p)
	}
	if n := s.laneReplicas("demo", EnvProd, "main"); n != 3 {
		t.Fatalf("replicas %d", n)
	}
	if used, err := s.stationDatabaseInitialized("v"); err != nil || !used {
		t.Fatalf("existing database not protected: %v %v", used, err)
	}
}

func TestReadinessPathFollowsTheImage(t *testing.T) {
	s, rt := lifecycleServer(t)
	setServerConfig(t, s, "rollout_ready_timeout_seconds", "5")
	var paths []string
	liveLane(t, s, rt, AppState{ActiveSlot: "blue", CurrentImage: "relay/demo:2", PreviousImage: "relay/demo:1"})
	if err := errors.Join(s.saveImageReadiness("relay/demo:1", "/old-health"), s.saveImageReadiness("relay/demo:2", "/new-health")); err != nil {
		t.Fatal(err)
	}
	rt.port = readinessProbe(t, func(r *http.Request) { paths = append(paths, r.URL.Path) })
	for _, step := range []struct {
		name, want string
		run        func() error
	}{
		{"restart", "/new-health", func() error {
			if w := postLane(s.handleAppRestart, demoLane); w.Code != 200 {
				return errors.New(w.Body.String())
			}
			return nil
		}},
		{"rollback", "/old-health", func() error {
			return s.swapContainer(nil, DeployRequest{App: "demo", Env: EnvProd, Branch: "main", HostPort: rt.port, Mode: "port"}, "relay/demo:1", "", nil)
		}},
	} {
		paths = nil
		if err := step.run(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if !strings.Contains(strings.Join(paths, " "), step.want) {
			t.Fatalf("%s probed %v, want %s", step.name, paths, step.want)
		}
	}
	// An image from before paths were recorded uses the lane's workspace.
	repo := s.workspaceRepoDir("demo", EnvProd, "main")
	if err := errors.Join(os.MkdirAll(repo, 0755), os.WriteFile(filepath.Join(repo, "relay.config.json"), []byte(`{"readiness_path":"/ws"}`), 0644)); err != nil {
		t.Fatal(err)
	}
	st := demoState(t, s)
	st.CurrentImage = "relay/demo:0"
	if err := s.saveAppState(st); err != nil {
		t.Fatal(err)
	}
	if p := s.imageReadinessPath("demo", EnvProd, "main", "relay/demo:0"); p != "/ws" {
		t.Fatalf("workspace path %q", p)
	}
	if p := s.imageReadinessPath("demo", EnvProd, "main", "relay/demo:older"); p != "" {
		t.Fatalf("guessed %q for an unrelated image", p)
	}
}

func TestDrainResumesAfterRestart(t *testing.T) {
	s, rt := lifecycleServer(t)
	liveLane(t, s, rt, AppState{ActiveSlot: "green", StandbySlot: "blue", DrainUntil: time.Now().Add(1500 * time.Millisecond).UnixMilli(), CurrentImage: "relay/demo:2"})
	old := appSlotContainerName("demo", EnvProd, "main", "blue")
	rt.running[old], rt.published[old] = true, rt.port
	if err := s.resumeLaneDrains(); err != nil {
		t.Fatal(err)
	}
	if st := demoState(t, s); st.StandbySlot != "blue" {
		t.Fatal("drain cut short")
	}
	waitFor(t, "standby to retire", func() bool { return demoState(t, s).StandbySlot == "" })
	if st := demoState(t, s); st.ActiveSlot != "green" || st.DrainUntil != 0 {
		t.Fatalf("%+v", st)
	}
}

// A drain timer of the previous release must not remove a candidate that a
// running deploy is starting in the same slot.
func TestDirectDrainWaitsForRunningDeploy(t *testing.T) {
	s, rt := lifecycleServer(t)
	liveLane(t, s, rt, AppState{ActiveSlot: "green", CurrentImage: "relay/demo:2"})
	candidate := appSlotContainerName("demo", EnvProd, "main", "blue")
	rt.running[candidate] = true
	release, _ := s.claimLane("demo", EnvProd, "main")
	defer release()
	s.retireDirectSlot(DeployRequest{App: "demo", Env: EnvProd, Branch: "main"}, "blue", time.Millisecond)
	time.Sleep(2500 * time.Millisecond)
	for _, e := range rt.events {
		if e == "remove:"+candidate {
			t.Fatal("drain removed the running deploy's candidate")
		}
	}
}

// stuckStation is a Station whose containers do not stop.
type stuckStation struct {
	*lifecycleRuntime
	stuck map[string]bool
}

func (m *stuckStation) Remove(name string) {
	m.mockRuntime.Remove(name)
	if !m.stuck[name] {
		delete(m.running, name)
	}
}

func stationLane(t *testing.T) (*Server, *stuckStation, string) {
	t.Helper()
	s, rt := lifecycleServer(t)
	station := &stuckStation{&lifecycleRuntime{mockRuntime: &mockRuntime{running: map[string]bool{}, published: map[string]int{}}}, map[string]bool{}}
	s.stationRuntime = station
	liveLane(t, s, rt, AppState{ActiveSlot: "blue", CurrentImage: "relay__demo__prod__main__1"})
	clear(rt.running)
	st := demoState(t, s)
	st.Engine = EngineStation
	if err := s.saveAppState(st); err != nil {
		t.Fatal(err)
	}
	db := stationServiceID("demo", EnvProd, "main", ServiceConfig{Name: "db"})
	other := stationServiceID("demo", EnvProd, "dev", ServiceConfig{Name: "db"})
	for branch, name := range map[string]string{"main": db, "dev": other} {
		if err := s.saveProjectService(&ProjectService{Project: "demo", Name: "db", Type: "postgres", Env: "prod", Branch: branch, Container: name, Volume: name + "-postgres-data"}); err != nil {
			t.Fatal(err)
		}
		station.running[name] = true
	}
	station.running[appSlotContainerName("demo", EnvProd, "main", "blue")] = true
	return s, station, db
}

func TestStationStopIncludesItsOwnDatabases(t *testing.T) {
	s, station, db := stationLane(t)
	if w := postLane(s.handleAppStop, demoLane); w.Code != 200 {
		t.Fatal(w.Body)
	}
	other := stationServiceID("demo", EnvProd, "dev", ServiceConfig{Name: "db"})
	if len(station.running) != 1 || !station.running[other] {
		t.Fatalf("running after stop: %v", station.running)
	}
	events := strings.Join(station.events, " ")
	if strings.Index(events, "__blue") > strings.Index(events, db) {
		t.Fatalf("database stopped before its app: %v", events)
	}
	if svc, err := s.getProjectService("demo", "prod", "main", "db"); err != nil || svc.Volume == "" {
		t.Fatalf("service record lost: %v", err)
	}
}

func TestStationStopFailureKeepsLaneAndProject(t *testing.T) {
	for _, target := range []string{"app", "database"} {
		for _, scope := range []string{"lane", "project"} {
			t.Run(scope+"/"+target, func(t *testing.T) {
				s, station, db := stationLane(t)
				name := db
				if target == "app" {
					name = appSlotContainerName("demo", EnvProd, "main", "blue")
				}
				station.stuck[name] = true
				remove := func() error {
					var err error
					if scope == "lane" {
						_, _, err = s.deleteLaneData("demo", EnvProd, "main")
					} else {
						_, _, err = s.deleteProjectData("demo")
					}
					return err
				}
				if err := remove(); err == nil || !strings.Contains(err.Error(), "still running") {
					t.Fatalf("stop failure not reported: %v", err)
				}
				if st := demoState(t, s); st.CurrentImage == "" {
					t.Fatal("lane state changed")
				}
				if _, err := s.getProjectService("demo", "prod", "main", "db"); err != nil {
					t.Fatal("service record deleted")
				}
				delete(station.stuck, name)
				if err := remove(); err != nil {
					t.Fatalf("retry: %v", err)
				}
				if _, err := s.getAppState("demo", EnvProd, "main"); !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("lane survived: %v", err)
				}
			})
		}
	}
}

func TestStationVolumeGuard(t *testing.T) {
	present := func(ok bool, err error) func(string) (bool, error) {
		return func(string) (bool, error) { return ok, err }
	}
	if err := guardStationVolume(false, "db", "v", present(false, nil)); err != nil {
		t.Fatalf("first start refused: %v", err)
	}
	if err := guardStationVolume(true, "db", "v", present(true, nil)); err != nil {
		t.Fatal(err)
	}
	if err := guardStationVolume(true, "db", "v", present(false, nil)); err == nil {
		t.Fatal("lost data would be replaced by an empty database")
	}
	if err := guardStationVolume(true, "db", "v", present(false, errStationVolumesUnsupported)); err == nil {
		t.Fatal("unknown volume state accepted")
	}
}

func TestScaleDoesNotUndoRunningRollout(t *testing.T) {
	s, _ := lifecycleServer(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 100 {
			_ = s.setLaneReplicas("demo", EnvProd, "main", 4)
		}
	}()
	for i := 1; i <= 100; i++ {
		s.setSlotPoolSize("demo", EnvProd, "main", "green", 2)
		if n := s.slotPoolSize("demo", EnvProd, "main", "green"); n != 2 {
			t.Fatalf("scale overwrote the slot pool: %d", n)
		}
	}
	<-done
}

func TestDeletingScaledLaneRemovesEveryReplica(t *testing.T) {
	for _, scope := range []string{"lane", "project"} {
		s, rt := lifecycleServer(t)
		liveLane(t, s, rt, AppState{ActiveSlot: "blue", CurrentImage: "relay/demo:1"})
		s.setSlotPoolSize("demo", EnvProd, "main", "blue", 3)
		for i := 1; i <= 3; i++ {
			rt.running[appSlotReplicaName("demo", EnvProd, "main", "blue", i)] = true
		}
		var err error
		if scope == "lane" {
			_, _, err = s.deleteLaneData("demo", EnvProd, "main")
		} else {
			_, _, err = s.deleteProjectData("demo")
		}
		if err != nil || len(rt.running) != 0 {
			t.Fatalf("%s: still running %v, %v", scope, rt.running, err)
		}
	}
}

func TestImagePortSurvivesReadinessUpdates(t *testing.T) {
	s, _ := lifecycleServer(t)
	s.saveImagePort("relay/demo:1", 3000)
	if _, known := s.recordedImageReadiness("relay/demo:1"); known {
		t.Fatal("a recorded port counted as a recorded readiness path")
	}
	if err := s.saveImageReadiness("relay/demo:1", "/up"); err != nil {
		t.Fatal(err)
	}
	if p := s.imagePort("relay/demo:1", 8080); p != 3000 {
		t.Fatalf("port %d", p)
	}
	if p := s.imagePort("relay/demo:2", 8080); p != 8080 {
		t.Fatalf("fallback %d", p)
	}
}

func TestViteMountDroppedOnlyWhenAppIsAFile(t *testing.T) {
	spec := ContainerSpec{Tmpfs: []string{"/tmp:rw", viteTempMount}}
	out := `error mounting "tmpfs" to rootfs at "/app/node_modules/.vite-temp": openat2 /app/node_modules/.vite-temp: not a directory`
	if got, ok := withoutViteTemp(spec, out); !ok || len(got.Tmpfs) != 1 || len(spec.Tmpfs) != 2 {
		t.Fatalf("not dropped: %v %v", got.Tmpfs, ok)
	}
	if _, ok := withoutViteTemp(spec, "port is already allocated"); ok {
		t.Fatal("retried an unrelated failure")
	}
	if _, ok := withoutViteTemp(ContainerSpec{Tmpfs: []string{"/tmp:rw"}}, out); ok {
		t.Fatal("would retry forever")
	}
}
