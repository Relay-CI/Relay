//go:build linux

package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestStationLinuxReleases deploys through relayd while clients keep sending
// requests: new versions, candidates that cannot start or exit at once, and a
// return to an earlier version. No request may fail, and a failed candidate
// must leave the serving version alone. Same setup as TestStationLinuxRollout.
func TestStationLinuxReleases(t *testing.T) {
	app, station := os.Getenv("RELAY_TEST_STATIC_HTTP"), os.Getenv("RELAY_STATION_BIN")
	if app == "" || station == "" {
		t.Skip("requires a Station binary and static HTTP fixture")
	}
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	s := newPreviewPortTestServer(t)
	s.stationRuntime = newStationRuntime(dir)
	build := func(binary, entry string) string {
		t.Helper()
		src, err := os.MkdirTemp(dir, "src")
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(binary)
		if err != nil {
			t.Fatal(err)
		}
		df := filepath.Join(src, "Dockerfile")
		if os.WriteFile(filepath.Join(src, "app"), data, 0755) != nil || os.WriteFile(df, []byte("FROM scratch\nCOPY app /app\nENTRYPOINT "+entry+"\n"), 0644) != nil {
			t.Fatal("write build context")
		}
		var log strings.Builder
		snapshot := "bench-" + newID()
		if _, err := s.buildStationSnapshot(context.Background(), src, df, snapshot, &log); err != nil {
			t.Fatalf("%v %s", err, log.String())
		}
		t.Cleanup(func() { os.RemoveAll(stationSnapshotDir(snapshot)) })
		return snapshot
	}
	good := build(app, `["/app"]`)
	missing := build(app, `["/not-there"]`)
	exits := build(station, `["/app", "version"]`)

	req := DeployRequest{App: "release", Env: EnvProd, Branch: "main", Engine: EngineStation, ServicePort: 8080, HostPort: 37491, Mode: "port", ReadinessPath: "/"}
	defer s.stopStationLane(req.App, req.Env, req.Branch)
	if err := s.setLaneReplicas(req.App, req.Env, req.Branch, 2); err != nil {
		t.Fatal(err)
	}
	deploy := func(snapshot, version string) error {
		return s.runStationApp(t.Logf, req, snapshot, map[string]string{"APP_VERSION": version})
	}
	fetch := func(c *http.Client) (string, error) {
		resp, err := c.Get("http://127.0.0.1:37491/")
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err == nil && resp.StatusCode != 200 {
			err = fmt.Errorf("HTTP %d %s", resp.StatusCode, b)
		}
		return string(b), err
	}
	serving := func(version string) {
		t.Helper()
		for range 8 { // covers both replicas
			if body, err := fetch(&http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}); err != nil || !strings.Contains(body, "version="+version+" ") {
				t.Fatalf("want %s, got %q %v", version, body, err)
			}
		}
	}
	if err := deploy(good, "one"); err != nil {
		t.Fatal(err)
	}
	serving("one")
	// The deploy pipeline saves the lane after its first release.
	if err := s.saveAppState(&AppState{App: req.App, Env: req.Env, Branch: req.Branch, Engine: EngineStation, Mode: req.Mode,
		HostPort: req.HostPort, ServicePort: req.ServicePort, TrafficMode: "edge", ActiveSlot: "blue"}); err != nil {
		t.Fatal(err)
	}

	var ok, failed atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: i%2 == 0}}
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := fetch(c); err != nil {
					if failed.Add(1) <= 3 {
						t.Errorf("request failed: %v", err)
					}
				} else {
					ok.Add(1)
				}
			}
		}()
	}
	finish := sync.OnceFunc(func() { close(stop); wg.Wait() })
	defer finish()

	for _, step := range []struct {
		snapshot, version, serves string
		fails                     bool
	}{
		{good, "two", "two", false},
		{missing, "bad", "two", true},
		{good, "three", "three", false},
		{exits, "bad", "three", true},
		{good, "one", "one", false}, // rollback starts the earlier version again
	} {
		began := time.Now()
		err := deploy(step.snapshot, step.version)
		if (err != nil) != step.fails {
			t.Fatalf("deploy %s: %v", step.version, err)
		}
		t.Logf("%s: %v in %s", step.version, err, time.Since(began).Round(time.Millisecond))
		serving(step.serves)
	}
	finish()
	t.Logf("%d requests served during releases, %d failed", ok.Load(), failed.Load())
	if ok.Load() < 100 {
		t.Fatal("too little traffic to prove anything")
	}
}
