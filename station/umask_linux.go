//go:build linux

package main

import (
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func unixUmask(mask int) int { return unix.Umask(mask) }

// applySocketGroup lets a non-root relayd use the daemon socket when
// STATION_SOCKET_GROUP names a group (mode 0660); otherwise root only (0600).
func applySocketGroup(path string) {
	name := strings.TrimSpace(os.Getenv("STATION_SOCKET_GROUP"))
	if name == "" {
		_ = os.Chmod(path, 0600)
		return
	}
	g, err := user.LookupGroup(name)
	if err != nil {
		_ = os.Chmod(path, 0600)
		return
	}
	gid, _ := strconv.Atoi(g.Gid)
	_ = os.Chown(path, 0, gid)
	_ = os.Chmod(path, 0660)
}

// runBaseDir holds per-boot runtime state: container writable layers,
// generated /etc files and IP/port leases. It defaults to /run/station
// (tmpfs) for root, where a mkdir costs ~5 µs instead of ~360 µs on WSL2's
// ext4. Writable-layer pages are charged to the writing container's memory
// cgroup, so a memory limit also bounds them. STATION_RUN_DIR overrides it
// (set it to a disk path to keep large writable layers out of RAM).
func runBaseDir() string {
	if d := strings.TrimSpace(os.Getenv("STATION_RUN_DIR")); d != "" {
		return d
	}
	var st unix.Statfs_t
	if os.Getuid() == 0 && unix.Statfs("/run", &st) == nil && st.Type == unix.TMPFS_MAGIC {
		return "/run/station"
	}
	return filepath.Join(stateBaseDir(), "run")
}
