//go:build linux

package main

// Process hardening applied by container init just before exec.
//
// The defaults follow Docker's (capability set, masked /proc paths, seccomp
// blocking kernel-administration syscalls and namespace creation) with three
// deliberate differences that make Station stricter:
//   - no_new_privs is on by default, so setuid binaries cannot raise privileges;
//   - CAP_NET_RAW and CAP_MKNOD are not granted (Podman does the same);
//   - a pids.max limit is always applied (see cgroup_linux.go).
//
// The seccomp filter is a deny-list (the listed syscalls return EPERM, and
// everything else is allowed), whereas Docker ships an allow-list. The
// deny-list covers the syscalls Docker blocks for unprivileged containers,
// but a new kernel syscall is allowed until it is added here. This is
// documented in docs/station-security.md.

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// defaultCaps is Docker's default capability set minus NET_RAW and MKNOD.
var defaultCaps = []string{
	"CHOWN", "DAC_OVERRIDE", "FSETID", "FOWNER", "SETGID", "SETUID",
	"SETFCAP", "SETPCAP", "NET_BIND_SERVICE", "SYS_CHROOT", "KILL", "AUDIT_WRITE",
}

var capNames = map[string]uintptr{
	"CHOWN": 0, "DAC_OVERRIDE": 1, "DAC_READ_SEARCH": 2, "FOWNER": 3, "FSETID": 4,
	"KILL": 5, "SETGID": 6, "SETUID": 7, "SETPCAP": 8, "LINUX_IMMUTABLE": 9,
	"NET_BIND_SERVICE": 10, "NET_BROADCAST": 11, "NET_ADMIN": 12, "NET_RAW": 13,
	"IPC_LOCK": 14, "IPC_OWNER": 15, "SYS_MODULE": 16, "SYS_RAWIO": 17,
	"SYS_CHROOT": 18, "SYS_PTRACE": 19, "SYS_PACCT": 20, "SYS_ADMIN": 21,
	"SYS_BOOT": 22, "SYS_NICE": 23, "SYS_RESOURCE": 24, "SYS_TIME": 25,
	"SYS_TTY_CONFIG": 26, "MKNOD": 27, "LEASE": 28, "AUDIT_WRITE": 29,
	"AUDIT_CONTROL": 30, "SETFCAP": 31, "MAC_OVERRIDE": 32, "MAC_ADMIN": 33,
	"SYSLOG": 34, "WAKE_ALARM": 35, "BLOCK_SUSPEND": 36, "AUDIT_READ": 37,
	"PERFMON": 38, "BPF": 39, "CHECKPOINT_RESTORE": 40,
}

// Capabilities never granted, even on request, because each one is a known
// container escape or host-administration primitive.
var forbiddenCaps = map[string]bool{
	"SYS_ADMIN": true, "SYS_MODULE": true, "SYS_RAWIO": true, "SYS_BOOT": true,
	"MAC_ADMIN": true, "MAC_OVERRIDE": true, "BPF": true, "PERFMON": true,
	"SYS_PTRACE": true, "DAC_READ_SEARCH": true, "SYS_TIME": true,
	"CHECKPOINT_RESTORE": true, "NET_ADMIN": true, "SYSLOG": true,
}

func normalizeCap(c string) string {
	return strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(c)), "CAP_")
}

// effectiveCaps computes the final capability set from defaults, drops and adds.
func effectiveCaps(drop, add []string) ([]string, error) {
	set := map[string]bool{}
	for _, c := range defaultCaps {
		set[c] = true
	}
	for _, c := range drop {
		c = normalizeCap(c)
		if c == "ALL" {
			set = map[string]bool{}
			continue
		}
		delete(set, c)
	}
	for _, c := range add {
		c = normalizeCap(c)
		if _, ok := capNames[c]; !ok {
			return nil, fmt.Errorf("unknown capability %q", c)
		}
		if forbiddenCaps[c] {
			return nil, fmt.Errorf("capability %s is not permitted in Station containers", c)
		}
		set[c] = true
	}
	out := make([]string, 0, len(set))
	for c := range set {
		out = append(out, c)
	}
	return out, nil
}

func capSet(keep []string) map[uintptr]bool {
	keepSet := map[uintptr]bool{}
	for _, c := range keep {
		if n, ok := capNames[c]; ok {
			keepSet[n] = true
		}
	}
	return keepSet
}

// dropBoundingCaps removes every capability not in keep from the bounding
// set. It needs CAP_SETPCAP in the effective set, so it runs before any
// switch to a non-root user.
func dropBoundingCaps(keep []string) error {
	keepSet := capSet(keep)
	lastCap := uintptr(40)
	if b, err := os.ReadFile("/proc/sys/kernel/cap_last_cap"); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			lastCap = uintptr(n)
		}
	}
	for c := uintptr(0); c <= lastCap; c++ {
		if keepSet[c] {
			continue
		}
		if err := unix.Prctl(unix.PR_CAPBSET_DROP, c, 0, 0, 0); err != nil && err != unix.EINVAL {
			return fmt.Errorf("drop bounding cap %d: %w", c, err)
		}
	}
	_ = unix.Prctl(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_CLEAR_ALL, 0, 0, 0)
	return nil
}

// setProcessCaps sets the permitted, effective and inheritable sets. For a
// non-root user the kernel clears them again at exec (no file capabilities),
// which matches Docker's behaviour for USER directives.
func setProcessCaps(keep []string) error {
	var data [2]unix.CapUserData
	for c := range capSet(keep) {
		data[c/32].Effective |= 1 << (c % 32)
		data[c/32].Permitted |= 1 << (c % 32)
		data[c/32].Inheritable |= 1 << (c % 32)
	}
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	if err := unix.Capset(&hdr, &data[0]); err != nil {
		return fmt.Errorf("capset: %w", err)
	}
	return nil
}

// applyCaps restricts all capability sets for a process that stays root.
func applyCaps(keep []string) error {
	if err := dropBoundingCaps(keep); err != nil {
		return err
	}
	return setProcessCaps(keep)
}

// ─── seccomp ──────────────────────────────────────────────────────────────────

const (
	seccompRetKillProcess = 0x80000000
	seccompRetErrno       = 0x00050000
	seccompRetAllow       = 0x7fff0000

	bpfLD   = 0x00
	bpfW    = 0x00
	bpfABS  = 0x20
	bpfJMP  = 0x05
	bpfJEQ  = 0x10
	bpfJGE  = 0x30
	bpfJSET = 0x40
	bpfK    = 0x00
	bpfRET  = 0x06
	bpfALU  = 0x04
	bpfAND  = 0x50
)

// Namespace-creating clone flags. Without CAP_SYS_ADMIN only CLONE_NEWUSER
// could succeed, but unprivileged user namespaces are a large kernel attack
// surface, so the filter refuses all of them as Docker's default profile does.
const cloneNSFlags = unix.CLONE_NEWNS | unix.CLONE_NEWUTS | unix.CLONE_NEWIPC |
	unix.CLONE_NEWUSER | unix.CLONE_NEWPID | unix.CLONE_NEWNET | unix.CLONE_NEWCGROUP

func bpfStmt(code uint16, k uint32) unix.SockFilter {
	return unix.SockFilter{Code: code, K: k}
}

func bpfJump(code uint16, k uint32, jt, jf uint8) unix.SockFilter {
	return unix.SockFilter{Code: code, Jt: jt, Jf: jf, K: k}
}

// buildSeccompFilter returns the BPF program. Layout:
//
//	check arch → kill on mismatch (prevents i386/x32 ABI bypass)
//	block x32 syscall numbers
//	clone: refuse namespace flags
//	clone3: ENOSYS so libc falls back to clone, which is filtered
//	each denied syscall → EPERM
//	allow
func buildSeccompFilter() []unix.SockFilter {
	const (
		offNr   = 0
		offArch = 4
		offArg0 = 16 // low 32 bits of args[0] on little-endian
	)
	denied := seccompDenied()
	var p []unix.SockFilter
	p = append(p,
		bpfStmt(bpfLD|bpfW|bpfABS, offArch),
		bpfJump(bpfJMP|bpfJEQ|bpfK, seccompAuditArch, 1, 0),
		bpfStmt(bpfRET|bpfK, seccompRetKillProcess),
		bpfStmt(bpfLD|bpfW|bpfABS, offNr),
	)
	if seccompX32Bit != 0 {
		p = append(p,
			bpfJump(bpfJMP|bpfJGE|bpfK, seccompX32Bit, 0, 1),
			bpfStmt(bpfRET|bpfK, seccompRetErrno|uint32(unix.EPERM)),
		)
	}
	// clone(flags, ...): flags & cloneNSFlags != 0 → EPERM
	p = append(p,
		bpfJump(bpfJMP|bpfJEQ|bpfK, uint32(unix.SYS_CLONE), 0, 4),
		bpfStmt(bpfLD|bpfW|bpfABS, offArg0),
		bpfJump(bpfJMP|bpfJSET|bpfK, uint32(cloneNSFlags), 0, 1),
		bpfStmt(bpfRET|bpfK, seccompRetErrno|uint32(unix.EPERM)),
		bpfStmt(bpfRET|bpfK, seccompRetAllow),
		bpfJump(bpfJMP|bpfJEQ|bpfK, uint32(unix.SYS_CLONE3), 0, 1),
		bpfStmt(bpfRET|bpfK, seccompRetErrno|uint32(unix.ENOSYS)),
	)
	for _, nr := range denied {
		p = append(p,
			bpfJump(bpfJMP|bpfJEQ|bpfK, uint32(nr), 0, 1),
			bpfStmt(bpfRET|bpfK, seccompRetErrno|uint32(unix.EPERM)),
		)
	}
	p = append(p, bpfStmt(bpfRET|bpfK, seccompRetAllow))
	return p
}

// seccompCommonDenied lists syscalls present on every supported architecture.
func seccompCommonDenied() []uintptr {
	return []uintptr{
		unix.SYS_ACCT, unix.SYS_ADD_KEY, unix.SYS_BPF, unix.SYS_CLOCK_ADJTIME,
		unix.SYS_CLOCK_SETTIME, unix.SYS_DELETE_MODULE, unix.SYS_FINIT_MODULE,
		unix.SYS_INIT_MODULE, unix.SYS_KCMP, unix.SYS_KEXEC_FILE_LOAD,
		unix.SYS_KEXEC_LOAD, unix.SYS_KEYCTL, unix.SYS_LOOKUP_DCOOKIE,
		unix.SYS_MOUNT, unix.SYS_MOVE_PAGES, unix.SYS_NAME_TO_HANDLE_AT,
		unix.SYS_NFSSERVCTL, unix.SYS_OPEN_BY_HANDLE_AT, unix.SYS_PERF_EVENT_OPEN,
		unix.SYS_PIVOT_ROOT, unix.SYS_PROCESS_VM_READV, unix.SYS_PROCESS_VM_WRITEV,
		unix.SYS_QUOTACTL, unix.SYS_REBOOT, unix.SYS_REQUEST_KEY, unix.SYS_SETNS,
		unix.SYS_SETTIMEOFDAY, unix.SYS_SWAPON, unix.SYS_SWAPOFF, unix.SYS_UMOUNT2,
		unix.SYS_UNSHARE, unix.SYS_USERFAULTFD, unix.SYS_SYSLOG,
		unix.SYS_FSOPEN, unix.SYS_FSCONFIG, unix.SYS_FSMOUNT, unix.SYS_FSPICK,
		unix.SYS_MOVE_MOUNT, unix.SYS_OPEN_TREE, unix.SYS_MOUNT_SETATTR,
	}
}

func installSeccomp() error {
	prog := buildSeccompFilter()
	fprog := unix.SockFprog{Len: uint16(len(prog)), Filter: &prog[0]}
	// SECCOMP_SET_MODE_FILTER with TSYNC so every thread of this (Go) process
	// is covered before exec.
	const seccompSetModeFilter = 1
	const seccompFilterFlagTsync = 1
	_, _, errno := unix.RawSyscall(unix.SYS_SECCOMP, seccompSetModeFilter, seccompFilterFlagTsync, uintptr(unsafe.Pointer(&fprog)))
	if errno != 0 {
		return fmt.Errorf("seccomp: %w", errno)
	}
	return nil
}

// ─── masked and read-only paths (Docker defaults) ────────────────────────────

var maskedPaths = []string{
	"/proc/acpi", "/proc/asound", "/proc/interrupts", "/proc/kcore", "/proc/keys",
	"/proc/latency_stats", "/proc/timer_list", "/proc/timer_stats",
	"/proc/sched_debug", "/proc/scsi", "/sys/firmware", "/sys/devices/virtual/powercap",
}

var readonlyPaths = []string{
	"/proc/bus", "/proc/fs", "/proc/irq", "/proc/sys", "/proc/sysrq-trigger",
}

func applyMaskedPaths() {
	for _, p := range maskedPaths {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		if fi.IsDir() {
			_ = unix.Mount("tmpfs", p, "tmpfs", unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "size=0")
		} else {
			_ = unix.Mount("/dev/null", p, "", unix.MS_BIND, "")
		}
	}
	for _, p := range readonlyPaths {
		if _, err := os.Stat(p); err != nil {
			continue
		}
		if err := unix.Mount(p, p, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
			continue
		}
		_ = unix.Mount(p, p, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY|unix.MS_REC|unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "")
	}
}

// ─── user resolution ──────────────────────────────────────────────────────────

type userSpec struct {
	UID, GID uint32
	Groups   []uint32
	Home     string
}

// resolveUser parses "uid", "uid:gid", "name" or "name:group" against the
// container's own /etc/passwd and /etc/group (relative to root).
func resolveUser(root, spec string) (*userSpec, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, nil
	}
	userPart, groupPart, hasGroup := strings.Cut(spec, ":")
	u := &userSpec{Home: "/"}
	passwd := parseColonFile(filepath.Join(root, "etc/passwd"))
	group := parseColonFile(filepath.Join(root, "etc/group"))

	if n, err := strconv.ParseUint(userPart, 10, 32); err == nil {
		u.UID = uint32(n)
		u.GID = u.UID
		for _, f := range passwd {
			if len(f) >= 6 && f[2] == userPart {
				if g, err := strconv.ParseUint(f[3], 10, 32); err == nil {
					u.GID = uint32(g)
				}
				u.Home = f[5]
				break
			}
		}
	} else {
		found := false
		for _, f := range passwd {
			if len(f) >= 6 && f[0] == userPart {
				uid, err1 := strconv.ParseUint(f[2], 10, 32)
				gid, err2 := strconv.ParseUint(f[3], 10, 32)
				if err1 != nil || err2 != nil {
					break
				}
				u.UID, u.GID, u.Home, found = uint32(uid), uint32(gid), f[5], true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("user %q not found in container /etc/passwd", userPart)
		}
	}
	if hasGroup {
		if n, err := strconv.ParseUint(groupPart, 10, 32); err == nil {
			u.GID = uint32(n)
		} else {
			found := false
			for _, f := range group {
				if len(f) >= 3 && f[0] == groupPart {
					if g, err := strconv.ParseUint(f[2], 10, 32); err == nil {
						u.GID, found = uint32(g), true
					}
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("group %q not found in container /etc/group", groupPart)
			}
		}
	}
	name := userPart
	for _, f := range passwd {
		if len(f) >= 3 && f[2] == strconv.FormatUint(uint64(u.UID), 10) {
			name = f[0]
			break
		}
	}
	for _, f := range group {
		if len(f) >= 4 && f[2] != "" {
			for _, m := range strings.Split(f[3], ",") {
				if m == name {
					if g, err := strconv.ParseUint(f[2], 10, 32); err == nil && uint32(g) != u.GID {
						u.Groups = append(u.Groups, uint32(g))
					}
				}
			}
		}
	}
	return u, nil
}

func parseColonFile(path string) [][]string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out [][]string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, strings.Split(line, ":"))
	}
	return out
}

func applyUser(u *userSpec) error {
	if u == nil {
		return nil
	}
	groups := make([]int, 0, len(u.Groups))
	for _, g := range u.Groups {
		groups = append(groups, int(g))
	}
	if err := unix.Setgroups(groups); err != nil {
		return fmt.Errorf("setgroups: %w", err)
	}
	// Raw syscalls: Go's Setresgid/Setresuid broadcast to all threads, which
	// is what we want, and they exist since Go 1.16.
	if err := unix.Setresgid(int(u.GID), int(u.GID), int(u.GID)); err != nil {
		return fmt.Errorf("setgid %d: %w", u.GID, err)
	}
	if err := unix.Setresuid(int(u.UID), int(u.UID), int(u.UID)); err != nil {
		return fmt.Errorf("setuid %d: %w", u.UID, err)
	}
	return nil
}

// Request a transition on this locked thread's next exec, for both init and
// exec. A missing kernel interface or unloaded profile must fail the launch.
func requestAppArmor(profile string) error {
	if profile == "unconfined" || len(profile) > 200 || strings.Trim(profile, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-.") != "" {
		return fmt.Errorf("invalid AppArmor profile name")
	}
	fd, err := unix.Open("/proc/thread-self/attr/apparmor/exec", unix.O_WRONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("AppArmor unavailable for profile %s: %w", profile, err)
	}
	defer unix.Close(fd)
	msg := []byte("exec " + profile)
	if n, err := unix.Write(fd, msg); err != nil || n != len(msg) {
		return fmt.Errorf("AppArmor refused profile %s (%d bytes): %v", profile, n, err)
	}
	return nil
}
