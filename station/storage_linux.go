//go:build linux

package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func defaultStateDir() string {
	if os.Getuid() == 0 {
		return "/var/lib/relay/station"
	}
	if d := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(d) {
		return filepath.Join(d, "relay", "station")
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".local", "state", "relay", "station")
	}
	return filepath.Join(os.TempDir(), "relay-native")
}

func ownedByCaller(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}

type fileMeta struct {
	uid, gid   uint32
	dev, inode uint64
	links      uint64
	rdev       uint64
	ctime      int64
}

func readMeta(_ string, info fs.FileInfo) fileMeta {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileMeta{}
	}
	return fileMeta{uid: st.Uid, gid: st.Gid, dev: uint64(st.Dev), inode: st.Ino, links: uint64(st.Nlink), rdev: uint64(st.Rdev), ctime: st.Ctim.Nano()}
}

func sameOwner(a, b fileMeta) bool { return a.uid == b.uid && a.gid == b.gid && a.rdev == b.rdev }

// applyMeta copies owner, extended attributes, mode and times. The owner comes
// first: changing it clears set-user-ID bits and file capabilities.
func applyMeta(from, to string, e sourceEntry) error {
	if err := os.Lchown(to, int(e.meta.uid), int(e.meta.gid)); err != nil {
		return err
	}
	if err := copyXattrs(from, to); err != nil {
		return fmt.Errorf("extended attributes of %s: %w", e.rel, err)
	}
	if e.info.Mode()&fs.ModeSymlink == 0 {
		if err := os.Chmod(to, e.info.Mode()); err != nil {
			return err
		}
	}
	ts := unix.NsecToTimespec(e.info.ModTime().UnixNano())
	return unix.UtimesNanoAt(unix.AT_FDCWD, to, []unix.Timespec{ts, ts}, unix.AT_SYMLINK_NOFOLLOW)
}

func copyXattrs(from, to string) error {
	size, err := unix.Llistxattr(from, nil)
	if err == unix.ENOTSUP || err == nil && size == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	names := make([]byte, size)
	if size, err = unix.Llistxattr(from, names); err != nil {
		return err
	}
	for _, name := range strings.Split(strings.TrimRight(string(names[:size]), "\x00"), "\x00") {
		n, err := unix.Lgetxattr(from, name, nil)
		if err != nil {
			return err
		}
		value := make([]byte, n)
		if n, err = unix.Lgetxattr(from, name, value); err != nil {
			return err
		}
		if err := unix.Lsetxattr(to, name, value[:n], 0); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

func copySpecial(to string, e sourceEntry) error {
	mode := uint32(e.info.Mode().Perm())
	switch {
	case e.info.Mode()&fs.ModeCharDevice != 0:
		mode |= unix.S_IFCHR
	case e.info.Mode()&fs.ModeDevice != 0:
		mode |= unix.S_IFBLK
	default:
		return fmt.Errorf("unsupported file type %v", e.info.Mode())
	}
	return unix.Mknod(to, mode, int(e.meta.rdev))
}

func freeBytes(dir string) (uint64, bool) {
	var st unix.Statfs_t
	if unix.Statfs(dir, &st) != nil {
		return 0, false
	}
	return st.Bavail * uint64(st.Bsize), true
}

// syncTree flushes the filesystem that holds dir.
func syncTree(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return unix.Syncfs(int(f.Fd()))
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func dropCache(f *os.File) { _ = unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED) }

func lockFile(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// recordRunning also accepts any other member of the container's cgroup. A
// PID on its own can belong to an unrelated process after a reboot.
func recordRunning(rec *ContainerRecord) bool {
	if rec.Cgroup {
		return len(cgroupPIDs(rec.ID)) > 0
	}
	return rec.PID > 0 && pidAlive(rec.PID)
}

func proxiesIn(dir string) []*SlotRecord {
	matches, _ := filepath.Glob(filepath.Join(dir, "proxies", "*", "proxy.json"))
	var out []*SlotRecord
	for _, m := range matches {
		var rec SlotRecord
		if raw, err := os.ReadFile(m); err == nil && json.Unmarshal(raw, &rec) == nil && rec.App == filepath.Base(filepath.Dir(m)) {
			out = append(out, &rec)
		}
	}
	return out
}

func runningWorkloads(dir string) []string {
	var out []string
	for _, rec := range recordsIn(dir) {
		if recordRunning(rec) {
			out = append(out, firstNonEmptyStr(rec.App, rec.ID))
		}
	}
	for _, rec := range proxiesIn(dir) {
		if isProxyProcess(rec) {
			out = append(out, "proxy "+rec.App)
		}
	}
	return out
}

// stopWorkloads stops the daemon, proxies and containers of dir but keeps
// their records, so the next daemon starts them again. Applications go before
// anything with a volume: a database can then shut down without clients.
func stopWorkloads(dir string, logf func(string, ...any)) error {
	if pid := lockHolder(filepath.Join(dir, "daemon.lock")); pid > 0 {
		args, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if !slices.Contains(strings.Split(string(args), "\x00"), "daemon") {
			return fmt.Errorf("process %d holds the daemon lock but is not a Station daemon", pid)
		}
		logf("stopping the Station daemon (pid %d)", pid)
		if err := terminatePID(pid, 10*time.Second); err != nil {
			return err
		}
	}
	for _, rec := range proxiesIn(dir) {
		if isProxyProcess(rec) {
			_ = killProcess(rec.PID)
		}
	}
	records := recordsIn(dir)
	slices.SortStableFunc(records, func(a, b *ContainerRecord) int { return min(len(a.Volumes), 1) - min(len(b.Volumes), 1) })
	for _, rec := range records {
		if rec.SupervisorPID > 0 && pidAlive(rec.SupervisorPID) {
			if exe, _ := os.Readlink(fmt.Sprintf("/proc/%d/exe", rec.SupervisorPID)); strings.HasPrefix(filepath.Base(exe), "station") {
				_ = terminatePID(rec.SupervisorPID, time.Second)
			}
		}
		if !recordRunning(rec) {
			continue
		}
		grace := time.Duration(rec.StopGraceMS) * time.Millisecond
		if grace <= 0 {
			grace = 5 * time.Second
		}
		if len(rec.Volumes) > 0 {
			grace = max(grace, 60*time.Second)
		}
		logf("stopping %s", firstNonEmptyStr(rec.App, rec.ID))
		_ = unix.Kill(rec.PID, unix.SIGTERM)
		deadline := time.Now().Add(grace)
		for pidAlive(rec.PID) && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		if pidAlive(rec.PID) {
			logf("%s ignored SIGTERM for %s and is killed", firstNonEmptyStr(rec.App, rec.ID), grace)
			_ = unix.Kill(rec.PID, unix.SIGKILL)
		}
		if rec.Cgroup {
			_ = cgroupKill(rec.ID, 5*time.Second)
		}
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		live := runningWorkloads(dir)
		if len(live) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("still running: %s", strings.Join(live, ", "))
		}
	}
}

// lockHolder returns the process that holds an flock on path.
func lockHolder(path string) int {
	var st unix.Stat_t
	if unix.Stat(path, &st) != nil {
		return 0
	}
	// Device numbers of some filesystems differ between stat and /proc/locks,
	// so the holder must also have the file open.
	data, _ := os.ReadFile("/proc/locks")
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 6 || f[1] != "FLOCK" || !strings.HasSuffix(f[5], ":"+strconv.FormatUint(st.Ino, 10)) {
			continue
		}
		pid, _ := strconv.Atoi(f[4])
		fds, _ := filepath.Glob(fmt.Sprintf("/proc/%d/fd/*", pid))
		for _, fd := range fds {
			var other unix.Stat_t
			if unix.Stat(fd, &other) == nil && other.Ino == st.Ino && other.Dev == st.Dev {
				return pid
			}
		}
	}
	return 0
}

// releaseHostNetwork removes the bridges and firewall tables of dir. Their
// names contain the state directory, so the next daemon could not use them and
// their subnets would clash. It restores networks and addresses from the
// container records, as after a host reboot. Nothing may be running.
func releaseHostNetwork(dir string) error {
	if os.Getuid() != 0 {
		return nil
	}
	if _, err := os.Stat(netStatePath()); err != nil {
		return nil
	}
	previous, had := os.LookupEnv("STATION_STATE_DIR")
	_ = os.Setenv("STATION_STATE_DIR", dir)
	defer func() {
		if had {
			_ = os.Setenv("STATION_STATE_DIR", previous)
		} else {
			_ = os.Unsetenv("STATION_STATE_DIR")
		}
	}()
	err := withNetState(func(s *networkState) error {
		for _, r := range s.Containers {
			r.Owner, r.VethHost, r.VethPeer = "", "", ""
		}
		return nil
	})
	if err != nil {
		return err
	}
	if _, err := removeUnusedNetworks(); err != nil {
		return err
	}
	return pruneBridgeRules(bridgeName, bridgeSubnet)
}

// storageWarning is reported by /health while data is in the old location.
var storageWarning string

// openDaemonStorage selects and locks the state directory, migrating old data
// first when nothing is running from it. Child processes inherit the choice.
func openDaemonStorage() (release func(), err error) {
	explicit := strings.TrimSpace(os.Getenv("STATION_STATE_DIR"))
	dir := resolveStateDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	unlock, err := lockFile(filepath.Join(dir, "daemon.lock"))
	if err != nil {
		return nil, fmt.Errorf("state already in use: %w", err)
	}
	release = unlock
	target := defaultStateDir()
	_, layoutErr := readLayout(dir)
	switch {
	case layoutErr == nil:
		// Already in use. writeLayout below checks the version.
	case explicit != "" || dir == target:
		if legacy := legacyStateDir(); legacy != "" && legacy != dir && !hasStationData(dir) {
			// Only reachable with an explicit directory.
			storageWarning = fmt.Sprintf("%s is empty but %s holds Station data; stop the daemon and run: STATION_STATE_DIR=%s station storage migrate --stop", dir, legacy, dir)
		} else if storageForeign() {
			storageWarning = "/tmp/relay-native holds Station data of another user and was ignored; to use it, check its contents, change its owner to root and restart the daemon"
		}
	default:
		if live := runningWorkloads(dir); len(live) > 0 {
			storageWarning = fmt.Sprintf("Station data is still in %s, which a reboot can delete; run: station storage migrate --stop", dir)
			break
		}
		err := releaseHostNetwork(dir)
		if err == nil {
			_, err = migrateStorage(dir, target, daemonLog)
		}
		if err != nil {
			storageWarning = fmt.Sprintf("Station data is still in %s, which a reboot can delete; the migration failed: %v", dir, err)
			break
		}
		lockNew, err := lockFile(filepath.Join(target, "daemon.lock"))
		if err != nil {
			unlock()
			return nil, fmt.Errorf("state already in use: %w", err)
		}
		release = func() { lockNew(); unlock() } // both, or an older daemon could still start on the original
		dir = target
	}
	if storageWarning != "" {
		daemonLog("WARNING: %s", storageWarning)
	}
	// The old location gets no marker, or it would never be migrated.
	if explicit != "" || dir == target {
		if err := writeLayout(dir); err != nil {
			release()
			return nil, err
		}
	}
	if err := os.Setenv("STATION_STATE_DIR", dir); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// storageForeign reports old data that legacyStateDir skips for its owner.
func storageForeign() bool {
	info, err := os.Lstat("/tmp/relay-native")
	return err == nil && info.IsDir() && !ownedByCaller(info) && hasStationData("/tmp/relay-native")
}
