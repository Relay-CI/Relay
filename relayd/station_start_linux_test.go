package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestStationBuildDefaults(t *testing.T) {
	for _, tc := range []struct{ network, forward, wantNet, wantForward string }{{"", "", "bridge", "auto"}, {"none", "off", "none", "off"}} {
		t.Setenv("STATION_BUILD_NETWORK", tc.network)
		t.Setenv("STATION_BUILD_FORWARD", tc.forward)
		cmd := exec.Command("station", "build-dockerfile")
		configureStationBuild(cmd)
		if !slices.Contains(cmd.Env, "STATION_BUILD_NETWORK="+tc.wantNet) || !slices.Contains(cmd.Env, "STATION_BUILD_FORWARD="+tc.wantForward) {
			t.Fatal(tc)
		}
	}
	t.Setenv("RELAY_BUILD_MEMORY_LIMIT", "5g")
	cmd := exec.Command("station", "build-dockerfile")
	configureStationBuild(cmd)
	if !slices.Contains(cmd.Env, "STATION_BUILD_MEMORY_LIMIT=5g") {
		t.Fatal("RELAY_BUILD_MEMORY_LIMIT does not reach Station builds")
	}
	t.Setenv("RELAY_TOKEN", "must-not-forward")
	t.Setenv("STATION_STATE_DIR", "/srv/test station")
	args := stationUnitArgs("/root/.relay/bin/station")
	if !slices.Contains(args, "--setenv=STATION_STATE_DIR=/srv/test station") || !slices.Contains(args, "--setenv=STATION_TCP=0") || strings.Contains(strings.Join(args, " "), "must-not-forward") || !slices.Equal(args[len(args)-2:], []string{"/root/.relay/bin/station", "daemon"}) {
		t.Fatal(args)
	}
}

func TestStationReadyAfterMigration(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "station.sock")
	t.Setenv("STATION_SOCKET", sock)
	t.Setenv("RELAY_STATION_DAEMON", "1")
	resetStationAgent()
	defer resetStationAgent()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	ready := make(chan error, 1)
	go func() { ready <- waitStationReady(ctx, sock, nil) }()
	time.Sleep(50 * time.Millisecond)
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"ok":true}`))
	})}
	go srv.Serve(l)
	defer srv.Close()
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	if err := ensureStationReady(ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RELAY_STATION_DAEMON", "0")
	if err := ensureStationReady(ctx, nil); err == nil {
		t.Fatal("disabled daemon was started")
	}
	cancel()
	if err := waitStationReady(ctx, sock, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// Use a disposable systemd unit and private storage, never the host daemon.
func TestStationTransientService(t *testing.T) {
	bin := os.Getenv("RELAY_TEST_SYSTEMD_STATION")
	if bin == "" {
		t.Skip("requires systemd and a test Station binary")
	}
	dir := t.TempDir()
	sock := filepath.Join(dir, "station.sock")
	t.Setenv("STATION_SOCKET", sock)
	t.Setenv("STATION_STATE_DIR", filepath.Join(dir, "state"))
	t.Setenv("STATION_RUN_DIR", filepath.Join(dir, "run"))
	t.Setenv("STATION_CGROUP_PARENT", "station-test-"+newID())
	unit := "relay-station-test-" + newID() + ".service"
	args := stationUnitArgs(bin)
	args[0] = "--unit=" + unit
	args = append([]string{"--setenv=STATION_SOCKET=" + sock}, args...)
	if out, err := exec.Command("systemd-run", args...).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	defer exec.Command("systemctl", "stop", unit).Run()
	defer resetStationAgent()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := waitStationReady(ctx, sock, t.Logf); err != nil {
		t.Fatal(err)
	}
}
