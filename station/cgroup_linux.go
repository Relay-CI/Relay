//go:build linux

package main

// cgroup v2 resource control.
//
// Every container gets its own cgroup under /sys/fs/cgroup/station/<id>. The
// child is cloned straight into it with CLONE_INTO_CGROUP, so it never runs
// unconstrained, even briefly. Stopping uses cgroup.kill, which atomically
// kills every process in the container, including ones that escaped the
// original process tree via double-fork. Statistics come from the same
// directory, so accounting covers all descendants, not just the main PID.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const cgroupRoot = "/sys/fs/cgroup"

// defaultPidsLimit stops fork bombs when no explicit limit is configured.
// Docker leaves pids unlimited by default; Station does not.
const defaultPidsLimit = 4096

var (
	cgroupInitOnce sync.Once
	cgroupInitErr  error
)

func cgroupParent() string {
	name := os.Getenv("STATION_CGROUP_PARENT")
	if name == "" {
		name = "station"
	}
	// Never reconcile or kill tasks outside a dedicated Station subtree.
	if name != "station" && (!strings.HasPrefix(name, "station-") || filepath.Base(name) != name || strings.ContainsAny(name, "\\\x00")) {
		panic("invalid STATION_CGROUP_PARENT: expected station-<name>")
	}
	return filepath.Join(cgroupRoot, name)
}

func cgroupPath(id string) string { return filepath.Join(cgroupParent(), id) }

// cgroupAvailable reports whether a writable unified hierarchy exists.
func cgroupEnsureParent() error {
	cgroupInitOnce.Do(func() {
		if _, err := os.Stat(filepath.Join(cgroupRoot, "cgroup.controllers")); err != nil {
			cgroupInitErr = fmt.Errorf("cgroup v2 not mounted at %s", cgroupRoot)
			return
		}
		if err := os.MkdirAll(cgroupParent(), 0755); err != nil {
			cgroupInitErr = fmt.Errorf("create %s: %w", cgroupParent(), err)
			return
		}
		want := []string{"cpu", "memory", "pids", "io"}
		avail, _ := os.ReadFile(filepath.Join(cgroupRoot, "cgroup.controllers"))
		var enable []string
		for _, c := range want {
			if bytes.Contains(avail, []byte(c)) {
				enable = append(enable, "+"+c)
			}
		}
		for _, dir := range []string{cgroupParent()} {
			for _, c := range enable {
				// One controller per write: an unavailable controller must not
				// block the others.
				_ = os.WriteFile(filepath.Join(dir, "cgroup.subtree_control"), []byte(c), 0644)
			}
		}
		got, _ := os.ReadFile(filepath.Join(cgroupParent(), "cgroup.subtree_control"))
		for _, c := range []string{"memory", "pids", "cpu"} {
			if !bytes.Contains(got, []byte(c)) {
				cgroupInitErr = fmt.Errorf("cgroup controller %q could not be delegated to %s", c, cgroupParent())
				return
			}
		}
	})
	return cgroupInitErr
}

// cgroupCreate makes the container cgroup, applies limits and returns an open
// directory fd suitable for SysProcAttr.CgroupFD. The caller closes it.
func cgroupCreate(id string, lim ResourceLimits) (int, error) {
	if err := cgroupEnsureParent(); err != nil {
		return -1, err
	}
	dir := cgroupPath(id)
	if err := os.Mkdir(dir, 0755); err != nil && !os.IsExist(err) {
		return -1, fmt.Errorf("create cgroup: %w", err)
	}
	if err := cgroupApply(dir, lim); err != nil {
		_ = os.Remove(dir)
		return -1, err
	}
	fd, err := unix.Open(dir, unix.O_DIRECTORY|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = os.Remove(dir)
		return -1, fmt.Errorf("open cgroup: %w", err)
	}
	return fd, nil
}

func cgroupApply(dir string, lim ResourceLimits) error {
	write := func(file, val string) error {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(val), 0644); err != nil {
			return fmt.Errorf("set %s=%s: %w", file, val, err)
		}
		return nil
	}
	pids := lim.PidsLimit
	switch {
	case pids == 0:
		if err := write("pids.max", strconv.Itoa(defaultPidsLimit)); err != nil {
			return err
		}
	case pids > 0:
		if err := write("pids.max", strconv.Itoa(pids)); err != nil {
			return err
		}
	}
	if lim.MemoryBytes > 0 {
		if err := write("memory.max", strconv.FormatInt(lim.MemoryBytes, 10)); err != nil {
			return err
		}
		swap := "0" // Docker semantics: --memory without --memory-swap caps swap too
		if lim.MemorySwapBytes < 0 {
			swap = "max"
		} else if lim.MemorySwapBytes > lim.MemoryBytes {
			swap = strconv.FormatInt(lim.MemorySwapBytes-lim.MemoryBytes, 10)
		}
		if _, err := os.Stat(filepath.Join(dir, "memory.swap.max")); err == nil {
			if err := write("memory.swap.max", swap); err != nil {
				return err
			}
		}
	}
	if lim.MemoryLowBytes > 0 {
		if err := write("memory.low", strconv.FormatInt(lim.MemoryLowBytes, 10)); err != nil {
			return err
		}
	}
	// One OOM kill takes down the whole container, never a random helper.
	_ = write("memory.oom.group", "1")
	if lim.CPUs > 0 {
		const period = 100000
		quota := int64(lim.CPUs * period)
		if quota < 1000 {
			quota = 1000
		}
		if err := write("cpu.max", fmt.Sprintf("%d %d", quota, period)); err != nil {
			return err
		}
	}
	if lim.CPUWeight > 0 {
		if err := write("cpu.weight", strconv.Itoa(clampInt(lim.CPUWeight, 1, 10000))); err != nil {
			return err
		}
	}
	if lim.IOWeight > 0 {
		_ = write("io.weight", "default "+strconv.Itoa(clampInt(lim.IOWeight, 1, 10000)))
	}
	return nil
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// cgroupKill atomically SIGKILLs every process in the cgroup and waits until
// it is empty, then removes it.
func cgroupKill(id string, wait time.Duration) error {
	dir := cgroupPath(id)
	if _, err := os.Stat(dir); err != nil {
		return nil
	}
	if err := os.WriteFile(filepath.Join(dir, "cgroup.kill"), []byte("1"), 0644); err != nil {
		// Kernels before 5.14 lack cgroup.kill: signal each member.
		for _, pid := range cgroupPIDs(id) {
			_ = unix.Kill(pid, unix.SIGKILL)
		}
	}
	if err := cgroupWaitEmpty(id, wait); err != nil {
		return err
	}
	return cgroupRemove(id)
}

// cgroupWaitEmpty blocks until cgroup.events reports populated 0. The kernel
// signals changes to that file as a file-modified event, so this does not
// busy-poll.
func cgroupWaitEmpty(id string, wait time.Duration) error {
	events := filepath.Join(cgroupPath(id), "cgroup.events")
	if !cgroupPopulated(events) {
		return nil
	}
	ifd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err == nil {
		defer unix.Close(ifd)
		_, err = unix.InotifyAddWatch(ifd, events, unix.IN_MODIFY)
	}
	deadline := time.Now().Add(wait)
	for cgroupPopulated(events) {
		left := time.Until(deadline)
		if left <= 0 {
			return fmt.Errorf("cgroup %s still populated after %s", id, wait)
		}
		if err != nil {
			time.Sleep(time.Millisecond)
			continue
		}
		ms := int(left / time.Millisecond)
		if ms > 50 {
			ms = 50 // re-check periodically in case an event is missed
		}
		fds := []unix.PollFd{{Fd: int32(ifd), Events: unix.POLLIN}}
		_, _ = unix.Poll(fds, ms)
		var buf [512]byte
		_, _ = unix.Read(ifd, buf[:])
	}
	return nil
}

func cgroupPopulated(eventsFile string) bool {
	b, err := os.ReadFile(eventsFile)
	if err != nil {
		return false
	}
	return bytes.Contains(b, []byte("populated 1"))
}

func cgroupRemove(id string) error {
	err := unix.Rmdir(cgroupPath(id))
	if err == nil || errors.Is(err, unix.ENOENT) {
		return nil
	}
	return err
}

func cgroupPIDs(id string) []int {
	b, err := os.ReadFile(filepath.Join(cgroupPath(id), "cgroup.procs"))
	if err != nil {
		return nil
	}
	var out []int
	for _, f := range strings.Fields(string(b)) {
		if n, err := strconv.Atoi(f); err == nil {
			out = append(out, n)
		}
	}
	return out
}

type CgroupStats struct {
	MemoryCurrent int64  `json:"memory_current"`
	MemoryPeak    int64  `json:"memory_peak,omitempty"`
	MemoryMax     int64  `json:"memory_max,omitempty"` // 0 = unlimited
	CPUUsageUSec  int64  `json:"cpu_usage_usec"`
	CPUThrottled  int64  `json:"cpu_throttled_usec,omitempty"`
	PidsCurrent   int64  `json:"pids_current"`
	PidsMax       int64  `json:"pids_max,omitempty"`
	OOMKills      int64  `json:"oom_kills"`
	OOMEvents     int64  `json:"oom_events"`
	IOReadBytes   int64  `json:"io_read_bytes"`
	IOWriteBytes  int64  `json:"io_write_bytes"`
	MemPressure   string `json:"memory_pressure,omitempty"`
	CPUPressure   string `json:"cpu_pressure,omitempty"`
}

// cgroupReadStats reads accounting for the whole container. Each file is a
// single small read; there are no per-container background samplers.
func cgroupReadStats(id string) (*CgroupStats, error) {
	dir := cgroupPath(id)
	if _, err := os.Stat(dir); err != nil {
		return nil, err
	}
	s := &CgroupStats{}
	s.MemoryCurrent = readInt(dir, "memory.current")
	s.MemoryPeak = readInt(dir, "memory.peak")
	s.MemoryMax = readInt(dir, "memory.max")
	s.PidsCurrent = readInt(dir, "pids.current")
	s.PidsMax = readInt(dir, "pids.max")
	kv := readKV(dir, "cpu.stat")
	s.CPUUsageUSec = kv["usage_usec"]
	s.CPUThrottled = kv["throttled_usec"]
	ev := readKV(dir, "memory.events")
	s.OOMKills = ev["oom_kill"]
	s.OOMEvents = ev["oom"]
	if b, err := os.ReadFile(filepath.Join(dir, "io.stat")); err == nil {
		for _, f := range strings.Fields(string(b)) {
			if v, ok := strings.CutPrefix(f, "rbytes="); ok {
				n, _ := strconv.ParseInt(v, 10, 64)
				s.IOReadBytes += n
			} else if v, ok := strings.CutPrefix(f, "wbytes="); ok {
				n, _ := strconv.ParseInt(v, 10, 64)
				s.IOWriteBytes += n
			}
		}
	}
	s.MemPressure = firstLine(dir, "memory.pressure")
	s.CPUPressure = firstLine(dir, "cpu.pressure")
	return s, nil
}

func readInt(dir, file string) int64 {
	b, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0 // "max"
	}
	return n
}

func readKV(dir, file string) map[string]int64 {
	out := map[string]int64{}
	b, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 {
			n, _ := strconv.ParseInt(f[1], 10, 64)
			out[f[0]] = n
		}
	}
	return out
}

func firstLine(dir, file string) string {
	b, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(string(b), "\n")
	return line
}

// releaseContainerCgroup kills stragglers and removes the container cgroup.
func releaseContainerCgroup(rec *ContainerRecord) {
	if rec != nil && rec.Cgroup {
		_ = cgroupKill(rec.ID, 5*time.Second)
	}
}
