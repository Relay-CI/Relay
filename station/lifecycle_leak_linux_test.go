package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// leftovers lists every kernel or run-time resource not owned by a container.
func leftovers() (out []string) {
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if strings.HasPrefix(i.Name, "vs") {
			out = append(out, "link "+i.Name)
		}
	}
	for _, pattern := range []string{
		filepath.Join(cgroupParent(), "*", "cgroup.procs"),
		filepath.Join(runBaseDir(), "etc", "*"),
		filepath.Join(runBaseDir(), "overlays", "*"),
		filepath.Join(stateBaseDir(), "containers", "*"),
	} {
		found, _ := filepath.Glob(pattern)
		out = append(out, found...)
	}
	if s, err := loadNetState(); err != nil {
		out = append(out, err.Error())
	} else {
		for key := range s.Containers {
			out = append(out, "address of "+key)
		}
	}
	return out
}

func expectClean(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		left := leftovers()
		if len(left) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("left behind: %v", left)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestIntegrationFailedStartsLeaveNothing(t *testing.T) {
	itSetup(t)
	expectClean(t)
	bad := []daemonRunContainerReq{
		{Command: []string{"/no/such/binary"}},
		{Command: sh("true"), Volumes: []string{"/no/such/host/path:/data:bind-must-exist"}, Tmpfs: []string{"/etc/hosts/x"}},
		{Command: sh("true"), User: "nobody-here"},
	}
	for i := 0; i < 12; i++ {
		req := bad[i%len(bad)]
		req.App, req.Image, req.NetMode = fmt.Sprintf("it-bad-%d", i), "alpine", "bridge"
		if resp, err := runContainerForDaemon(req); err == nil {
			itStop(req.App)
			t.Fatalf("case %d started: %+v", i%len(bad), resp)
		}
	}
	expectClean(t)
}

// Stop at arbitrary moments of a crash loop, including mid-respawn.
func TestIntegrationStopDuringRestart(t *testing.T) {
	itSetup(t)
	expectClean(t)
	for i := 0; i < 40; i++ {
		app := fmt.Sprintf("it-race-%d", i)
		if _, err := runContainerForDaemon(daemonRunContainerReq{App: app, Image: "alpine", NetMode: "bridge", Command: sh("exit 3"), Restart: "always"}); err != nil {
			t.Fatal(err)
		}
		// The first restart begins about 100 ms after the exit.
		time.Sleep(100*time.Millisecond + time.Duration(i)*500*time.Microsecond)
		itStop(app)
	}
	expectClean(t)
}

// A daemon that died between launch and acknowledgement leaves a starting
// record, with the workload already running.
func TestIntegrationUnacknowledgedStartIsRemoved(t *testing.T) {
	itSetup(t)
	resp := itRun(t, daemonRunContainerReq{Image: "alpine", NetMode: "bridge", Command: sh("sleep 60"), Restart: "always"})
	rec, err := loadRecord(resp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveRecord(&ContainerRecord{ID: rec.ID, App: rec.App, Starting: true}); err != nil {
		t.Fatal(err)
	}
	registry.Lock()
	m := registry.byID[rec.ID]
	delete(registry.byID, rec.ID)
	registry.Unlock()
	m.mu.Lock()
	m.stopping = true // this process still reaps the child
	m.mu.Unlock()
	reconcileOnStart()
	if pidAlive(resp.PID) {
		t.Fatal("orphan still running")
	}
	if _, err := os.Stat(containerDir(rec.ID)); !os.IsNotExist(err) {
		t.Fatal("record kept")
	}
	expectClean(t)
}
