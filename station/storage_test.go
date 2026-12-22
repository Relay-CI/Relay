package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func seedStorage(t *testing.T) (src, dst string) {
	t.Helper()
	root := t.TempDir()
	src, dst = filepath.Join(root, "old"), filepath.Join(root, "new", "station")
	id := "0a1b2c3d"
	record, _ := json.Marshal(map[string]any{
		"id": id, "app": "db", "dir": filepath.Join(src, "workdirs", id), "started": "2026-12-22T00:00:00Z", "pid": 0,
		"volumes":      []string{filepath.Join(src, "volumes", "data") + ":/data", "/srv/x:/x"},
		"env":          map[string]string{"CONTAINER_VOLUMES": filepath.Join(src, "volumes", "data") + ":/data,/srv/x:/x", "NOTE": src},
		"memory_exact": json.Number("9007199254740993"),
	})
	for name, body := range map[string]string{
		"volumes/data/base/1": "rows", "volumes/data/big": strings.Repeat("0123456789", 300000),
		"volumes/empty/.keep": "", "snapshots/app/bin": "binary", "oci-cache/x/index.json": "{}",
		"containers/" + id + "/config.json": string(record), "containers/" + id + "/output.log": "log",
		"proxies/web/proxy.json": `{"app":"web","proxy_port":80,"journal":"abc"}`, "future/unknown": "keep",
		"run/network.json": "{}", "builds/tmp/x": "junk", "daemon.lock": "",
	} {
		path := filepath.Join(src, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return src, dst
}

func checkMigrated(t *testing.T, src, dst string) {
	t.Helper()
	for _, name := range []string{"volumes/data/base/1", "volumes/data/big", "volumes/empty/.keep", "snapshots/app/bin", "containers/0a1b2c3d/output.log", "proxies/web/proxy.json", "future/unknown"} {
		a, errA := os.ReadFile(filepath.Join(src, name))
		b, errB := os.ReadFile(filepath.Join(dst, name))
		if errA != nil || errB != nil || name != "proxies/web/proxy.json" && string(a) != string(b) {
			t.Errorf("%s: %v %v", name, errA, errB)
		}
	}
	for _, name := range []string{"run", "builds", "daemon.lock", stagingDir} {
		if _, err := os.Lstat(filepath.Join(dst, name)); !os.IsNotExist(err) {
			t.Errorf("%s was migrated or left behind", name)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dst, "containers", "0a1b2c3d", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rec map[string]any
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	volume := filepath.Join(dst, "volumes", "data") + ":/data"
	env := rec["env"].(map[string]any)
	if rec["volumes"].([]any)[0] != volume || rec["volumes"].([]any)[1] != "/srv/x:/x" || env["CONTAINER_VOLUMES"] != volume+",/srv/x:/x" ||
		rec["dir"] != filepath.Join(dst, "workdirs", "0a1b2c3d") || env["NOTE"] != src || !strings.Contains(string(raw), "9007199254740993") {
		t.Errorf("record = %s", raw)
	}
	old, _ := os.ReadFile(filepath.Join(src, "containers", "0a1b2c3d", "config.json"))
	if strings.Contains(string(old), "station") {
		t.Error("the original record was changed")
	}
}

// Interrupt the migration at every step in turn. Until it completes the
// original stays the active, unchanged copy.
func TestStorageMigrationResumesAfterEveryInterruption(t *testing.T) {
	defer func() { migrationStep = func(string) error { return nil } }()
	stop := errors.New("interrupted")
	for at := 1; ; at++ {
		src, dst := seedStorage(t)
		n := 0
		migrationStep = func(string) error {
			if n++; n == at {
				return stop
			}
			return nil
		}
		_, err := migrateStorage(src, dst, t.Logf)
		if err == nil {
			if at < 10 {
				t.Fatalf("only %d interruption points", at)
			}
			return
		}
		if !errors.Is(err, stop) {
			t.Fatal(err)
		}
		if _, err := readLayout(dst); err == nil {
			t.Fatalf("step %d: an incomplete copy is marked as in use", at)
		}
		// The original is used again before the retry.
		if err := os.WriteFile(filepath.Join(src, "volumes", "data", "base", "1"), []byte("newer rows"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(src, "volumes", "empty", ".keep")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "volumes", "empty", ".keep"), []byte("again"), 0600); err != nil {
			t.Fatal(err)
		}
		migrationStep = func(string) error { return nil }
		if _, err := migrateStorage(src, dst, t.Logf); err != nil {
			t.Fatalf("resume after step %d: %v", at, err)
		}
		checkMigrated(t, src, dst)
	}
}

func TestStorageMigrationDetectsCorruptionAndChanges(t *testing.T) {
	defer func() { migrationStep = func(string) error { return nil } }()
	for name, damage := range map[string]func(src, dst string) error{
		"contents": func(_, dst string) error {
			return os.WriteFile(filepath.Join(dst, stagingDir, "data", "volumes", "data", "base", "1"), []byte("r0ws"), 0600)
		},
		"missing": func(_, dst string) error {
			return os.Remove(filepath.Join(dst, stagingDir, "data", "snapshots", "app", "bin"))
		},
		"source": func(src, _ string) error {
			return os.WriteFile(filepath.Join(src, "volumes", "data", "new"), []byte("late write"), 0600)
		},
	} {
		src, dst := seedStorage(t)
		migrationStep = func(step string) error {
			if step == "copied" {
				return damage(src, dst)
			}
			return nil
		}
		if _, err := migrateStorage(src, dst, t.Logf); err == nil {
			t.Fatalf("%s: damage was accepted", name)
		}
		if _, err := readLayout(dst); err == nil {
			t.Fatalf("%s: a bad copy is marked as in use", name)
		}
		migrationStep = func(string) error { return nil }
		if _, err := migrateStorage(src, dst, t.Logf); err != nil {
			t.Fatalf("%s: retry: %v", name, err)
		}
		checkMigrated(t, src, dst)
	}
}

func TestStorageMigrationRefusesConflicts(t *testing.T) {
	src, dst := seedStorage(t)
	if err := os.MkdirAll(filepath.Join(dst, "volumes", "other"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := migrateStorage(src, dst, t.Logf); err == nil || !strings.Contains(err.Error(), "both") {
		t.Fatalf("merged two data directories: %v", err)
	}
	if _, err := migrateStorage(src, filepath.Join(src, "inside"), t.Logf); err == nil {
		t.Fatal("target inside the source was accepted")
	}
	if err := os.WriteFile(filepath.Join(dst, layoutFile), []byte(`{"version":99}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeLayout(dst); err == nil {
		t.Fatal("a newer storage layout was accepted")
	}
}

// Lane names are user input and the default state directory is longer than the
// old one under /tmp, so the control socket path can exceed the kernel limit.
func TestControlSocketWithLongLaneName(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux socket paths")
	}
	t.Setenv("STATION_STATE_DIR", filepath.Join(t.TempDir(), strings.Repeat("d", 60)))
	app := "relay__" + strings.Repeat("a", 60) + "__prod__main"
	if err := os.MkdirAll(proxyDir(app), 0700); err != nil {
		t.Fatal(err)
	}
	serveProxyControl(app, func(uint64, *SlotRecord) bool { return true })
	c, err := dialProxyControl(app, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintln(c, "reload")
	reply := make([]byte, 3)
	if _, err := io.ReadFull(c, reply); err != nil || string(reply) != "ok\n" {
		t.Fatalf("reply %q: %v", reply, err)
	}
}
