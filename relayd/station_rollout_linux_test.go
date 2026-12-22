//go:build linux

package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// Run with a static Linux HTTP binary in an isolated network namespace.
func TestStationLinuxRollout(t *testing.T) {
	app := os.Getenv("RELAY_TEST_STATIC_HTTP")
	if app == "" || os.Getenv("RELAY_STATION_BIN") == "" {
		t.Skip("requires a Station binary and static HTTP fixture")
	}
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	ctx := filepath.Join(dir, "src")
	if err := os.Mkdir(ctx, 0755); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(app)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(ctx, "app"), data, 0755); err != nil {
		t.Fatal(err)
	}
	df := filepath.Join(ctx, "Dockerfile")
	if err = os.WriteFile(df, []byte("FROM scratch\nCOPY app /app\nENTRYPOINT [\"/app\"]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	s := newPreviewPortTestServer(t)
	rt := newStationRuntime(dir)
	s.stationRuntime = rt
	log, err := os.Create(filepath.Join(dir, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	snapshot := "bench-" + newID()
	manifest, err := s.buildStationSnapshot(context.Background(), ctx, df, snapshot, log)
	if err != nil {
		log.Seek(0, 0)
		out, _ := io.ReadAll(log)
		t.Fatalf("%v %s", err, out)
	}
	if _, err := s.buildStationSnapshot(context.Background(), ctx, df, snapshot, log); err == nil {
		t.Fatal("duplicate build replaced immutable snapshot")
	}
	defer os.RemoveAll(stationSnapshotDir(snapshot))
	if len(manifest.Entrypoint) != 1 {
		t.Fatal("missing command")
	}
	req := DeployRequest{stationVolumes: []string{"records:/data"}, App: "fixture", Env: EnvProd, Branch: "main", Engine: EngineStation, ServicePort: 8080, HostPort: 37481, Mode: "port", ReadinessPath: "/"}
	defer s.stopStationLane(req.App, req.Env, req.Branch)
	if err := s.setLaneReplicas(req.App, req.Env, req.Branch, 2); err != nil {
		t.Fatal(err)
	}
	if err := s.runStationApp(t.Logf, req, snapshot, nil); err != nil {
		t.Fatal(err)
	}
	if !rt.IsRunning(appSlotContainerName(req.App, req.Env, req.Branch, "blue")) {
		t.Fatal("candidate not running")
	}
	if !runtimeHTTPReadyOnPath("127.0.0.1:37481", "/__relay/health") {
		t.Fatal("proxy unavailable")
	}
	name := appSlotContainerName(req.App, req.Env, req.Branch, "blue")
	if stats := collectStationStats([]string{name}); stats[name].MemUsage == 0 {
		t.Fatal("missing Station RSS")
	}

	if !rt.IsRunning(appSlotReplicaName(req.App, req.Env, req.Branch, "blue", 2)) {
		t.Fatal("missing replica")
	}
	if err := s.setLaneReplicas(req.App, req.Env, req.Branch, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.runStationApp(t.Logf, req, snapshot, nil); err != nil {
		t.Fatal("scale", err)
	}
	if !rt.IsRunning(appSlotContainerName(req.App, req.Env, req.Branch, "green")) {
		t.Fatal("scale failed")
	}
	req.App = "fixturetcp"
	req.Mode = "tcp"
	req.HostPort = 37482
	req.ReadinessPath = ""
	defer s.stopStationLane(req.App, req.Env, req.Branch)
	if err := s.runStationApp(t.Logf, req, snapshot, nil); err != nil {
		t.Fatal("tcp", err)
	}
	if !runtimeHTTPReadyOnPath("127.0.0.1:37482", "/") {
		t.Fatal("tcp route unavailable")
	}
	req.App = "fixtureworker"
	req.Mode = "worker"
	req.HostPort = 0
	defer s.stopStationLane(req.App, req.Env, req.Branch)
	if err := s.runStationApp(t.Logf, req, snapshot, nil); err != nil {
		t.Fatal("worker", err)
	}
	if rt.IsRunning(appBaseContainerName(req.App, req.Env, req.Branch)) {
		t.Fatal("worker unexpectedly published")
	}
}
