//go:build linux

package main

import (
	"os"
	"testing"
	"time"
)

func TestIntegrationNamedVolumeLifecycle(t *testing.T) {
	itSetup(t)
	req := daemonRunContainerReq{App: "station-it-volume", Image: "alpine", User: "12001:12002", Volumes: []string{"data-it:/data"}, Command: sh(`set -e; test "$(stat -c %u:%g /data)" = "12001:12002"; echo persisted >/data/entry; echo wrote; sleep 60`)}
	first := itRun(t, req)
	waitLog(t, first.ID, "wrote", 5*time.Second)
	itStop(req.App)
	req.Volumes = []string{"data-it:/data:ro"}
	req.Command = sh(`set -e; grep -q persisted /data/entry; if echo changed > /data/entry; then exit 1; fi; echo readonly; sleep 60`)
	second := itRun(t, req)
	waitLog(t, second.ID, "readonly", 5*time.Second)
	itStop(req.App)
	req.User = "13001:13002"
	req.Command = sh(`set -e; test "$(stat -c %u:%g /data)" = "12001:12002"; grep -q persisted /data/entry; echo survived; sleep 60`)
	third := itRun(t, req)
	waitLog(t, third.ID, "survived", 5*time.Second)
}

func TestRejectNamedVolumeSymlink(t *testing.T) {
	t.Setenv("STATION_VOLUME_BASE", t.TempDir())
	if err := os.Symlink(t.TempDir(), managedVolumePath("untrusted")); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveVolumeSpec("untrusted:/data"); err == nil {
		t.Fatal("named volume followed a symlink")
	}
}
