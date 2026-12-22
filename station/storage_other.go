//go:build !linux

package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Only records and snapshot copies live here on Windows and macOS. Volumes and
// databases are inside WSL2 and are moved by the daemon there.
func defaultStateDir() string {
	if d, err := os.UserCacheDir(); err == nil && filepath.IsAbs(d) {
		if home, err := os.UserHomeDir(); err == nil && strings.HasSuffix(d, filepath.Join("Library", "Caches")) {
			d = filepath.Join(home, "Library", "Application Support") // macOS deletes caches
		}
		return filepath.Join(d, "Relay", "Station")
	}
	return filepath.Join(os.TempDir(), "relay-native")
}

func ownedByCaller(fs.FileInfo) bool { return true } // the user's own profile

type fileMeta struct {
	dev, inode uint64
	links      uint64
	ctime      int64
}

func readMeta(string, fs.FileInfo) fileMeta { return fileMeta{links: 1} }
func sameOwner(_, _ fileMeta) bool          { return true }

func applyMeta(_, to string, e sourceEntry) error {
	if e.info.Mode()&fs.ModeSymlink != 0 {
		return nil
	}
	if err := os.Chtimes(to, e.info.ModTime(), e.info.ModTime()); err != nil {
		return err
	}
	return os.Chmod(to, e.info.Mode())
}

func copySpecial(_ string, e sourceEntry) error {
	return fmt.Errorf("unsupported file type %v", e.info.Mode())
}

func freeBytes(string) (uint64, bool) { return 0, false }
func syncTree(string) error           { return nil }
func syncDir(string) error            { return nil }
func dropCache(*os.File)              {}

func runningWorkloads(dir string) []string {
	var out []string
	for _, rec := range recordsIn(dir) {
		var stub struct {
			DaemonManaged bool `json:"daemon_managed"`
		}
		raw, _ := os.ReadFile(filepath.Join(dir, "containers", rec.ID, "config.json"))
		// The PID of a stub belongs to WSL2.
		if json.Unmarshal(raw, &stub) == nil && !stub.DaemonManaged && rec.PID > 0 && rec.ExitCode == nil && pidAlive(rec.PID) {
			out = append(out, rec.App)
		}
	}
	return out
}

func stopWorkloads(dir string, _ func(string, ...any)) error {
	if live := runningWorkloads(dir); len(live) > 0 {
		return fmt.Errorf("stop these first: %s", strings.Join(live, ", "))
	}
	return nil
}

func releaseHostNetwork(string) error { return nil }
