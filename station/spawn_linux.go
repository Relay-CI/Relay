//go:build linux

package main

// Container creation.
//
// The parent (daemon or CLI) clones a re-exec of this binary into fresh PID,
// mount, UTS, IPC, cgroup and (optionally) network namespaces, directly
// inside the container's cgroup (CLONE_INTO_CGROUP), and receives a pidfd for
// race-free supervision. Two pipes connect parent and child:
//
//	fd 3  spec pipe   parent → child: the JSON initSpec. The child blocks on it,
//	                   so the parent can attach networking first.
//	fd 4  status pipe child → parent: CLOEXEC in the child. EOF with no data
//	                   means exec succeeded; any data is an init error.
//
// The status pipe turns "did the container really start?" into a synchronous
// answer instead of a guess, and gives a precise exec timestamp.
//
// Init ordering is chosen so that no path inside an untrusted image is ever
// resolved against the host filesystem: the rootfs is mounted and pivoted
// into first, and every host resource (device nodes, /etc/hosts, volumes) is
// opened as an O_PATH descriptor beforehand and bind-mounted through
// /proc/self/fd after the pivot. A symlink in an image therefore cannot
// redirect a write or mount to the host.

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const initMagic = "__station_init__"

const alpineURL = "https://dl-cdn.alpinelinux.org/alpine/v3.19/releases/x86_64/alpine-minirootfs-3.19.1-x86_64.tar.gz"

func platformName() string            { return "linux (namespaces + cgroup v2 + pivot_root + seccomp)" }
func platformSetupRootfsHint() string { return "Download Alpine Linux mini rootfs" }

func platformSkipImagePrep(_ string) bool { return false }

func resolveDir(dir string, cmdArgs []string) (string, []string) { return dir, cmdArgs }

func isContainerInit() bool { return len(os.Args) > 1 && os.Args[1] == initMagic }

func runContainerInit() { containerInit() }

func pidAlive(pid int) bool { return pid > 0 && syscall.Kill(pid, 0) == nil }

// killProcess sends SIGTERM, waits for exit without polling (pidfd), then
// SIGKILL after the grace period.
func killProcess(pid int) error { return terminatePID(pid, 4*time.Second) }

func terminatePID(pid int, grace time.Duration) error {
	if !pidAlive(pid) {
		return nil
	}
	pfd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		// Very old kernel: fall back to polling.
		_ = syscall.Kill(pid, syscall.SIGTERM)
		deadline := time.Now().Add(grace)
		for time.Now().Before(deadline) {
			if !pidAlive(pid) {
				return nil
			}
			time.Sleep(5 * time.Millisecond)
		}
		return syscall.Kill(pid, syscall.SIGKILL)
	}
	defer unix.Close(pfd)
	_ = unix.PidfdSendSignal(pfd, unix.SIGTERM, nil, 0)
	if pidfdWait(pfd, grace) {
		return nil
	}
	_ = unix.PidfdSendSignal(pfd, unix.SIGKILL, nil, 0)
	pidfdWait(pfd, 2*time.Second)
	return nil
}

// pidfdWait blocks until the process exits or the timeout passes.
func pidfdWait(pfd int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		ms := int(time.Until(deadline) / time.Millisecond)
		if ms < 0 {
			return false
		}
		fds := []unix.PollFd{{Fd: int32(pfd), Events: unix.POLLIN}}
		n, err := unix.Poll(fds, ms)
		if err == unix.EINTR {
			continue
		}
		return err == nil && n > 0
	}
}

// ─── init spec ────────────────────────────────────────────────────────────────

type initSpec struct {
	AppArmor string   `json:"apparmor,omitempty"`
	Rootfs   string   `json:"rootfs"`
	Overlay  *ovSpec  `json:"overlay,omitempty"`
	Args     []string `json:"args"`
	Env      []string `json:"env"`
	Cwd      string   `json:"cwd,omitempty"`
	Hostname string   `json:"hostname"`

	Net     string `json:"net"` // bridge | host | none
	IP      string `json:"ip,omitempty"`
	Prefix  int    `json:"prefix,omitempty"`
	Gateway string `json:"gateway,omitempty"`

	Volumes []string `json:"volumes,omitempty"` // resolved host:container[:ro]
	Tmpfs   []string `json:"tmpfs,omitempty"`
	EtcDir  string   `json:"etc_dir"` // host dir with hosts, resolv.conf, hostname

	ReadOnly   bool     `json:"read_only,omitempty"`
	User       string   `json:"user,omitempty"`
	Caps       []string `json:"caps"`
	NoNewPrivs bool     `json:"no_new_privs"`
	Seccomp    bool     `json:"seccomp"`
	Rootless   bool     `json:"rootless,omitempty"`
	Cgroupns   bool     `json:"cgroupns,omitempty"`
	Trace      bool     `json:"trace,omitempty"`
}

var initT0 time.Time

func initMark(s *initSpec, step string) {
	if s.Trace {
		fmt.Fprintf(os.Stderr, "[station-init] %-12s %7.3f ms\n", step, float64(time.Since(initT0).Microseconds())/1000)
	}
}

type ovSpec struct {
	Lower, Upper, Work string
}

// spawnResult describes a started container.
type spawnResult struct {
	PID    int
	PidFD  int // -1 if unsupported; owned by the caller
	Cmd    *exec.Cmd
	Phases map[string]time.Duration
}

// doSpawn keeps the historical signature used by the CLI and supervisor.
func doSpawn(rec *ContainerRecord, foreground bool, logWriter io.Writer) (int, error) {
	if foreground {
		res, err := spawnContainer(rec, os.Stdin, os.Stdout, os.Stdout)
		if err != nil {
			return 0, err
		}
		if res.PidFD >= 0 {
			unix.Close(res.PidFD)
		}
		return 0, res.Cmd.Wait()
	}
	res, err := spawnContainer(rec, nil, logWriter, logWriter)
	if err != nil {
		return 0, err
	}
	if res.PidFD >= 0 {
		unix.Close(res.PidFD)
	}
	go res.Cmd.Wait() // reap
	return res.PID, nil
}

var (
	selfExeOnce sync.Once
	selfExe     string
	selfExeErr  error
)

func stationExecutable() (string, error) {
	selfExeOnce.Do(func() { selfExe, selfExeErr = os.Executable() })
	return selfExe, selfExeErr
}

// spawnContainer creates the namespaces and cgroup, attaches networking and
// waits until the workload has exec'd (or failed). The caller owns Cmd and
// must Wait on it.
func spawnContainer(rec *ContainerRecord, stdin io.Reader, stdout, stderr io.Writer) (*spawnResult, error) {
	phases := map[string]time.Duration{}
	mark := func(name string, since time.Time) { phases[name] = time.Since(since) }
	tAll := time.Now()

	self, err := stationExecutable()
	if err != nil {
		return nil, fmt.Errorf("resolve executable: %w", err)
	}
	rootless := os.Getuid() != 0
	spec, err := buildInitSpec(rec, rootless)
	if err != nil {
		return nil, err
	}

	// Spec pipe (child reads fd 3) and status pipe (child writes fd 4).
	specR, specW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	statR, statW, err := os.Pipe()
	if err != nil {
		specR.Close()
		specW.Close()
		return nil, err
	}
	closeAll := func() {
		specR.Close()
		specW.Close()
		statR.Close()
		statW.Close()
	}

	child := exec.Command(self, initMagic)
	// Init performs serial work on a pinned thread. Do not export the
	// daemon environment or this scheduling setting to the application.
	child.Env = []string{"GOMAXPROCS=1"}
	child.Stdin, child.Stdout, child.Stderr = stdin, stdout, stderr
	child.ExtraFiles = []*os.File{specR, statW}

	flags := uintptr(syscall.CLONE_NEWPID | syscall.CLONE_NEWNS | syscall.CLONE_NEWUTS | syscall.CLONE_NEWIPC)
	if spec.Net == "bridge" || spec.Net == "none" {
		flags |= syscall.CLONE_NEWNET
	}
	pidfd := -1
	attr := &syscall.SysProcAttr{Pdeathsig: 0, PidFD: &pidfd}

	// Cgroup: create and clone straight into it.
	tCg := time.Now()
	cgFD := -1
	if !rootless {
		fd, cgErr := cgroupCreate(rec.ID, rec.Limits)
		if cgErr == nil {
			cgFD = fd
			attr.UseCgroupFD = true
			attr.CgroupFD = fd
			rec.Cgroup = true
			flags |= syscall.CLONE_NEWCGROUP
			spec.Cgroupns = true
		} else {
			closeAll()
			return nil, fmt.Errorf("cgroup v2 required for process isolation: %w", cgErr)
		}
	} else if rec.Limits != (ResourceLimits{}) {
		closeAll()
		return nil, fmt.Errorf("rootless resource limits require delegated cgroups")
	}
	mark("cgroup", tCg)

	if rootless {
		flags |= syscall.CLONE_NEWUSER
		attr.UidMappings = []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}}
		attr.GidMappings = []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}}
		attr.GidMappingsEnableSetgroups = false
	}
	attr.Cloneflags = flags
	child.SysProcAttr = attr

	tClone := time.Now()
	startErr := child.Start()
	if cgFD >= 0 {
		unix.Close(cgFD)
	}
	if startErr != nil {
		closeAll()
		if rec.Cgroup {
			_ = cgroupRemove(rec.ID)
		}
		return nil, fmt.Errorf("clone: %w", startErr)
	}
	mark("clone", tClone)
	specR.Close()
	statW.Close()
	pid := child.Process.Pid

	fail := func(err error) (*spawnResult, error) {
		specW.Close()
		statR.Close()
		if pidfd >= 0 {
			_ = unix.PidfdSendSignal(pidfd, unix.SIGKILL, nil, 0)
			unix.Close(pidfd)
		} else {
			_ = child.Process.Kill()
		}
		_ = child.Wait()
		if rec.Cgroup {
			_ = cgroupKill(rec.ID, 2*time.Second)
		}
		return nil, err
	}

	// Overlap mount preparation with the host netlink round trip. The
	// second frame is a commit barrier. EOF, including a daemon crash, is
	// never permission for init to execute the workload.
	hostLink := ""
	tSpec := time.Now()
	enc := json.NewEncoder(specW)
	if err := enc.Encode(spec); err != nil {
		return fail(fmt.Errorf("send init spec: %w", err))
	}
	mark("send_spec", tSpec)
	if spec.Net == "bridge" {
		tNet := time.Now()
		if hostLink, err = setupContainerNetwork(rec, pid); err != nil {
			return fail(fmt.Errorf("network setup: %w", err))
		}
		mark("network_host", tNet)
	}
	tSpec = time.Now()
	if err := enc.Encode(true); err != nil {
		return fail(fmt.Errorf("commit init: %w", err))
	}
	specW.Close()

	// Wait for exec (EOF) or an init error.
	_ = statR.SetReadDeadline(time.Now().Add(30 * time.Second))
	msg, readErr := io.ReadAll(statR)
	statR.Close()
	mark("init_to_exec", tSpec)
	if len(msg) > 0 {
		return fail(fmt.Errorf("container init: %s", strings.TrimSpace(string(msg))))
	}
	if readErr != nil {
		return fail(fmt.Errorf("container init did not finish: %w", readErr))
	}
	// An app may exit at once, taking its interface with it. Only a port that
	// exists but never forwards is a network failure.
	if hostLink != "" {
		tPort := time.Now()
		if err := waitPortForwarding(hostLink, 5*time.Second); err != nil && !errors.Is(err, unix.ENODEV) {
			return fail(fmt.Errorf("network setup: %w", err))
		}
		mark("port_forwarding", tPort)
	}
	phases["spawn_total"] = time.Since(tAll)
	return &spawnResult{PID: pid, PidFD: pidfd, Cmd: child, Phases: phases}, nil
}

// buildInitSpec turns a record into the exact instructions for init.
func buildInitSpec(rec *ContainerRecord, rootless bool) (*initSpec, error) {
	caps, err := effectiveCaps(rec.CapDrop, rec.CapAdd)
	if err != nil {
		return nil, err
	}
	s := &initSpec{
		Rootfs:   rec.Dir,
		Args:     rec.Command,
		Env:      containerEnv(rec),
		Cwd:      rec.ContainerCwd,
		Hostname: firstNonEmptyStr(rec.App, rec.ID),
		IP:       rec.IP,
		Prefix:   rec.PrefixLen,
		Gateway:  rec.Gateway,
		Tmpfs:    rec.Tmpfs,
		ReadOnly: rec.ReadOnly,
		User:     rec.User, AppArmor: rec.AppArmor,
		Caps:       caps,
		NoNewPrivs: !rec.AllowPrivEsc,
		Seccomp:    true,
		Rootless:   rootless,
		Trace:      os.Getenv("STATION_TRACE") == "1",
	}
	if len(s.Args) == 0 {
		return nil, fmt.Errorf("no command to run")
	}
	switch rec.NetMode {
	case "bridge":
		s.Net = "bridge"
	case "none":
		s.Net = "none"
	default:
		s.Net = "host"
	}
	if hn := strings.TrimSpace(rec.Env["CONTAINER_HOSTNAME"]); hn != "" {
		s.Hostname = hn
	}
	if len(s.Hostname) > 63 {
		s.Hostname = s.Hostname[:63]
	}
	if rec.OverlayActive && rec.WorkDir != "" {
		lower, err := imageLowerDir(rec.Image)
		if err != nil {
			return nil, err
		}
		s.Overlay = &ovSpec{Lower: lower, Upper: filepath.Join(rec.WorkDir, "upper"), Work: filepath.Join(rec.WorkDir, "work")}
		s.Rootfs = filepath.Join(rec.WorkDir, "merged")
		for _, d := range []string{s.Overlay.Upper, s.Overlay.Work, s.Rootfs} {
			if err := os.MkdirAll(d, 0755); err != nil { // no-op unless /run was cleared
				return nil, err
			}
		}
	}
	vols, err := resolveVolumeSpecs(rec.Volumes)
	if err != nil {
		return nil, err
	}
	s.Volumes = vols
	etc := filepath.Join(runBaseDir(), "etc", rec.ID)
	if err := writeContainerEtc(etc, rec, s); err != nil {
		return nil, err
	}
	s.EtcDir = etc
	return s, nil
}

// containerEnv builds the workload environment. Later sources override
// earlier ones and every key appears exactly once (getenv returns the first
// match, so duplicates silently ignored image PATH settings before).
func containerEnv(rec *ContainerRecord) []string {
	env := map[string]string{
		"PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME": "/root",
	}
	order := []string{"PATH", "HOME"}
	set := func(k, v string) {
		if _, ok := env[k]; !ok {
			order = append(order, k)
		}
		env[k] = v
	}
	if term := rec.Env["TERM"]; term != "" {
		set("TERM", term)
	}
	for _, k := range sortedKeys(rec.UserEnv) {
		if !isProtectedContainerEnvKey(k) {
			set(k, rec.UserEnv[k])
		}
	}
	set("CONTAINER_ID", rec.ID)
	if rec.Port > 0 {
		set("PORT", strconv.Itoa(rec.Port))
	}
	if rec.App != "" {
		set("APP_NAME", rec.App)
	}
	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, k+"="+env[k])
	}
	return out
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// writeContainerEtc prepares hosts, resolv.conf and hostname in the
// container's private state directory. They are bind-mounted into the
// container; the image's own files are never written.
func writeContainerEtc(dir string, rec *ContainerRecord, s *initSpec) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	hosts := []string{"127.0.0.1\tlocalhost", "::1\tlocalhost ip6-localhost ip6-loopback"}
	if s.IP != "" {
		names := []string{s.Hostname}
		if rec.App != "" && rec.App != s.Hostname {
			names = append(names, rec.App)
		}
		hosts = append(hosts, s.IP+"\t"+strings.Join(names, " "))
	} else {
		hosts = append(hosts, "127.0.1.1\t"+s.Hostname)
	}
	for _, raw := range rec.ExtraHosts {
		name, ip, ok := strings.Cut(strings.TrimSpace(raw), ":")
		name, ip = strings.TrimSpace(name), strings.TrimSpace(ip)
		if ok && name != "" && ip != "" && !strings.ContainsAny(name+ip, " \t\n") {
			hosts = append(hosts, ip+"\t"+name)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "hosts"), []byte(strings.Join(hosts, "\n")+"\n"), 0644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "hostname"), []byte(s.Hostname+"\n"), 0644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "resolv.conf"), []byte(containerResolvConf(s.Net)), 0644)
}

// containerResolvConf reuses the host's resolvers when a container can reach
// them. Loopback resolvers (systemd-resolved, WSL's DNS tunnel) are only
// reachable from the host network namespace.
func containerResolvConf(netMode string) string {
	b, err := os.ReadFile("/etc/resolv.conf")
	if err == nil && netMode == "host" {
		return string(b)
	}
	return bridgeResolvers(string(b), func() string {
		// systemd-resolved's host stub is not reachable inside the namespace.
		upstream, _ := os.ReadFile("/run/systemd/resolve/resolv.conf")
		return string(upstream)
	})
}

func bridgeResolvers(primary string, upstream func() string) string {
	var keep []string
	has := false
	read := func(config string, includeOptions bool) {
		for _, line := range strings.Split(config, "\n") {
			f := strings.Fields(line)
			if len(f) < 2 {
				continue
			}
			if f[0] == "nameserver" {
				ip := net.ParseIP(f[1])
				if ip.To4() == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.String() == "10.255.255.254" {
					continue
				}
				keep = append(keep, "nameserver "+ip.String())
				has = true
			} else if includeOptions && (f[0] == "search" || f[0] == "options") {
				keep = append(keep, strings.Join(f, " "))
			}
		}
	}
	read(primary, true)
	if !has {
		read(upstream(), false)
	}
	if !has {
		keep = append(keep, "nameserver 1.1.1.1", "nameserver 8.8.8.8")
	}
	return strings.Join(keep, "\n") + "\n"
}

// ─── container init (runs inside the new namespaces) ─────────────────────────

// containerInit never returns. Failures are reported on fd 4 and exit 127.
func containerInit() {
	// Capabilities, no_new_privs and the exec are per-thread: keep them all on
	// this OS thread.
	runtime.LockOSThread()
	initT0 = time.Now()
	status := os.NewFile(4, "status")
	unix.CloseOnExec(4)
	die := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		_, _ = status.Write([]byte(msg))
		fmt.Fprintln(os.Stderr, "station init: "+msg)
		os.Exit(127)
	}
	specFile := os.NewFile(3, "spec")
	dec := json.NewDecoder(specFile)
	var s initSpec
	if err := dec.Decode(&s); err != nil {
		die("parse spec: %v", err)
	}
	initMark(&s, "spec")
	if err := initSetup(&s); err != nil {
		die("%v", err)
	}
	var commit bool
	if err := dec.Decode(&commit); err != nil || !commit {
		die("missing init commit")
	}
	specFile.Close()
	initMark(&s, "commit")
	if s.Net == "bridge" || s.Net == "none" {
		ip := s.IP
		if s.Net == "none" {
			ip = ""
		}
		if err := configureContainerNet(ip, s.Prefix, s.Gateway); err != nil {
			die("network: %v", err)
		}
	}
	initMark(&s, "network")
	binary, err := lookPathIn(s.Args[0], s.Env)
	if err != nil {
		die("%v", err)
	}
	if err := initFinalize(&s); err != nil {
		die("%v", err)
	}
	initMark(&s, "finalize")
	err = unix.Exec(binary, s.Args, s.Env)
	die("exec %s: %v", binary, err)
}

func initSetup(s *initSpec) error {
	_ = unix.Sethostname([]byte(s.Hostname))

	// Nothing mounted below may propagate back to the host.
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make / private: %w", err)
	}

	// 1. Root filesystem: an overlay owned by this mount namespace (it vanishes
	//    with the container, so a crash cannot leak it), or a bind of a dir.
	rootfs := s.Rootfs
	if s.Overlay != nil {
		opts := "lowerdir=" + s.Overlay.Lower + ",upperdir=" + s.Overlay.Upper + ",workdir=" + s.Overlay.Work
		if err := unix.Mount("overlay", rootfs, "overlay", unix.MS_NODEV, opts); err != nil {
			return fmt.Errorf("overlay mount: %w", err)
		}
	} else {
		if err := unix.Mount(rootfs, rootfs, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
			return fmt.Errorf("bind rootfs: %w", err)
		}
	}

	initMark(s, "rootfs")
	// 2. Capture every host resource before the host disappears from view.
	//    open_tree(OPEN_TREE_CLONE) yields a detached copy of the mount that
	//    can be attached after pivot_root with move_mount. On kernels without
	//    the new mount API (< 5.2) the old root stays attached under a private
	//    put_old directory until the binds are done.
	type hostRef struct {
		src    string
		tree   int // open_tree fd, or -1
		pathFD int // O_PATH fd for the legacy path, or -1
		target string
		dir    bool
		flags  uintptr
	}
	var refs []*hostRef
	newAPI := true
	addRef := func(src, target string, flags uintptr) error {
		var st unix.Stat_t
		if err := unix.Stat(src, &st); err != nil {
			return fmt.Errorf("%s: %w", src, err)
		}
		r := &hostRef{src: src, tree: -1, pathFD: -1, target: target, dir: st.Mode&unix.S_IFMT == unix.S_IFDIR, flags: flags}
		if newAPI {
			fd, err := unix.OpenTree(unix.AT_FDCWD, src, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC|unix.AT_RECURSIVE)
			if err == nil {
				r.tree = fd
			} else if errors.Is(err, unix.ENOSYS) {
				newAPI = false
			} else {
				return fmt.Errorf("clone mount %s: %w", src, err)
			}
		}
		if r.tree < 0 {
			fd, err := unix.Open(src, unix.O_PATH|unix.O_CLOEXEC, 0)
			if err != nil {
				return fmt.Errorf("open %s: %w", src, err)
			}
			r.pathFD = fd
		}
		refs = append(refs, r)
		return nil
	}
	devNodes := []string{"null", "zero", "full", "random", "urandom", "tty"}
	for _, d := range devNodes {
		if _, err := os.Stat("/dev/" + d); err == nil {
			if err := addRef("/dev/"+d, "/dev/"+d, 0); err != nil {
				return err
			}
		}
	}
	nDev := len(refs)
	for _, name := range []string{"hosts", "resolv.conf", "hostname"} {
		if err := addRef(filepath.Join(s.EtcDir, name), "/etc/"+name, 0); err != nil {
			return err
		}
	}
	for _, v := range s.Volumes {
		src, dst, opts, ok := parseVolumeSpec(v)
		if !ok || src == "" || dst == "" {
			continue
		}
		fl := uintptr(unix.MS_NOSUID | unix.MS_NODEV)
		for _, o := range strings.Split(opts, ",") {
			if o == "ro" {
				fl |= unix.MS_RDONLY
			}
		}
		if err := addRef(src, filepath.Clean("/"+dst), fl); err != nil {
			return fmt.Errorf("volume: %w", err)
		}
	}

	initMark(s, "open_tree")
	// 3. pivot_root into the rootfs.
	if err := unix.Chdir(rootfs); err != nil {
		return fmt.Errorf("chdir rootfs: %w", err)
	}
	const putOld = ".station-oldroot"
	legacy := false
	for _, r := range refs {
		if r.tree < 0 {
			legacy = true
		}
	}
	if legacy {
		if fi, err := os.Lstat(putOld); err == nil && !fi.IsDir() {
			return fmt.Errorf("image contains a non-directory %s", putOld)
		}
		_ = os.Mkdir(putOld, 0700)
		if err := unix.PivotRoot(".", putOld); err != nil {
			return fmt.Errorf("pivot_root: %w", err)
		}
	} else {
		if err := unix.PivotRoot(".", "."); err != nil {
			return fmt.Errorf("pivot_root: %w", err)
		}
		if err := unix.Unmount(".", unix.MNT_DETACH); err != nil {
			return fmt.Errorf("detach old root: %w", err)
		}
	}
	if err := unix.Chdir("/"); err != nil {
		return err
	}
	// From here on, every path resolves inside the container.
	attach := func(r *hostRef) error {
		if r.dir {
			_ = os.MkdirAll(r.target, 0755)
		} else {
			_ = os.MkdirAll(filepath.Dir(r.target), 0755)
			if _, err := os.Lstat(r.target); err != nil {
				if f, err := os.OpenFile(r.target, os.O_CREATE|os.O_WRONLY, 0644); err == nil {
					f.Close()
				}
			}
		}
		if r.tree >= 0 {
			if err := unix.MoveMount(r.tree, "", unix.AT_FDCWD, r.target, unix.MOVE_MOUNT_F_EMPTY_PATH); err != nil {
				return fmt.Errorf("attach %s: %w", r.target, err)
			}
			unix.Close(r.tree)
		} else {
			if err := unix.Mount("/proc/self/fd/"+strconv.Itoa(r.pathFD), r.target, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
				return fmt.Errorf("bind %s: %w", r.target, err)
			}
			unix.Close(r.pathFD)
		}
		if r.flags != 0 {
			if err := unix.Mount("", r.target, "", unix.MS_BIND|unix.MS_REMOUNT|r.flags, ""); err != nil && r.flags&unix.MS_RDONLY != 0 {
				return fmt.Errorf("remount %s read-only: %w", r.target, err)
			}
		}
		return nil
	}

	initMark(s, "pivot")
	// 4. /proc, /sys, /dev
	mkdirs := func(p string, mode os.FileMode) { _ = os.MkdirAll(p, mode) }
	mkdirs("/proc", 0555)
	if err := unix.Mount("proc", "/proc", "proc", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); err != nil {
		return fmt.Errorf("mount /proc: %w", err)
	}
	mkdirs("/sys", 0555)
	sysFlags := uintptr(unix.MS_RDONLY | unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC)
	if s.Net != "host" {
		if err := unix.Mount("sysfs", "/sys", "sysfs", sysFlags, ""); err == nil && s.Cgroupns {
			_ = unix.Mount("cgroup2", "/sys/fs/cgroup", "cgroup2", sysFlags, "")
		}
	} else if !s.Rootless {
		if err := unix.Mount("sysfs", "/sys", "sysfs", sysFlags, ""); err == nil && s.Cgroupns {
			_ = unix.Mount("cgroup2", "/sys/fs/cgroup", "cgroup2", sysFlags, "")
		}
	}
	mkdirs("/dev", 0755)
	if err := unix.Mount("tmpfs", "/dev", "tmpfs", unix.MS_NOSUID|unix.MS_NOEXEC, "mode=755,size=65536k"); err != nil {
		return fmt.Errorf("mount /dev: %w", err)
	}
	for _, r := range refs[:nDev] {
		if err := attach(r); err != nil {
			return err
		}
	}
	mkdirs("/dev/pts", 0755)
	ptsOpts := "newinstance,ptmxmode=0666,mode=0620"
	if !s.Rootless {
		ptsOpts += ",gid=5"
	}
	if err := unix.Mount("devpts", "/dev/pts", "devpts", unix.MS_NOSUID|unix.MS_NOEXEC, ptsOpts); err == nil {
		_ = os.Symlink("pts/ptmx", "/dev/ptmx")
	}
	mkdirs("/dev/shm", 01777)
	_ = unix.Mount("shm", "/dev/shm", "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "mode=1777,size=65536k")
	mkdirs("/dev/mqueue", 0755)
	_ = unix.Mount("mqueue", "/dev/mqueue", "mqueue", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "")
	for link, target := range map[string]string{"fd": "/proc/self/fd", "stdin": "/proc/self/fd/0", "stdout": "/proc/self/fd/1", "stderr": "/proc/self/fd/2"} {
		_ = os.Symlink(target, "/dev/"+link)
	}

	initMark(s, "proc+sys+dev")
	// 5. Volumes and /etc files.
	for _, r := range refs[nDev:] {
		if err := attach(r); err != nil {
			return err
		}
	}
	if legacy {
		if err := unix.Unmount("/"+putOld, unix.MNT_DETACH); err != nil {
			return fmt.Errorf("detach old root: %w", err)
		}
		_ = os.Remove("/" + putOld)
	}

	// 6. tmpfs mounts: "/path[:opts]"
	for _, t := range s.Tmpfs {
		path, opts, _ := strings.Cut(t, ":")
		path = filepath.Clean("/" + strings.TrimSpace(path))
		mkdirs(path, 01777)
		fl, data := tmpfsFlags(opts)
		if err := unix.Mount("tmpfs", path, "tmpfs", fl, data); err != nil {
			return fmt.Errorf("tmpfs %s: %w", path, err)
		}
	}

	initMark(s, "binds+tmpfs")
	// 7. Mask kernel interfaces that leak host information or allow writes.
	applyMaskedPaths()

	initMark(s, "masks")
	if s.ReadOnly {
		if err := unix.Mount("", "/", "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY|unix.MS_NODEV, ""); err != nil {
			return fmt.Errorf("read-only rootfs: %w", err)
		}
	}

	cwd := s.Cwd
	if cwd == "" {
		cwd = "/"
	}
	if !strings.HasPrefix(cwd, "/") {
		cwd = "/" + cwd
	}
	if !s.ReadOnly {
		mkdirs(cwd, 0755)
	}
	if err := unix.Chdir(cwd); err != nil {
		return fmt.Errorf("chdir %s: %w", cwd, err)
	}
	_ = unix.Setrlimit(unix.RLIMIT_NOFILE, &unix.Rlimit{Cur: 1048576, Max: 1048576})
	return nil
}

// initFinalize drops privileges. Order matters: user switch, then capability
// bounding (needs CAP_SETPCAP), then no_new_privs, then seccomp last.
func initFinalize(s *initSpec) error {
	if s.AppArmor != "" {
		if err := requestAppArmor(s.AppArmor); err != nil {
			return err
		}
	}
	u, err := resolveUser("/", s.User)
	if err != nil {
		return err
	}
	if u != nil {
		if err := giveStdio(u); err != nil {
			return err
		}
	}
	if err := dropBoundingCaps(s.Caps); err != nil {
		return err
	}
	if u != nil {
		// Keep the permitted set across setuid so it can be trimmed below.
		_ = unix.Prctl(unix.PR_SET_KEEPCAPS, 1, 0, 0, 0)
		if err := applyUser(u); err != nil {
			return err
		}
		_ = unix.Prctl(unix.PR_SET_KEEPCAPS, 0, 0, 0, 0)
		for i, e := range s.Env {
			if e == "HOME=/root" && u.Home != "" {
				s.Env[i] = "HOME=" + u.Home
			}
		}
	}
	if err := setProcessCaps(s.Caps); err != nil {
		return err
	}
	if s.NoNewPrivs {
		if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
			return fmt.Errorf("no_new_privs: %w", err)
		}
	}
	if s.Seccomp {
		if err := installSeccomp(); err != nil {
			return err
		}
	}
	return nil
}

// giveStdio lets the app's user open /dev/stdout and /dev/stderr by name, as
// nginx does. The descriptors work without it, but opening one again checks the
// owner of the log behind it. /dev/null and other devices stay as they are.
func giveStdio(u *userSpec) error {
	for fd := 0; fd <= 2; fd++ {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return fmt.Errorf("stat stdio %d: %w", fd, err)
		}
		if kind := st.Mode & unix.S_IFMT; st.Uid == u.UID || kind != unix.S_IFREG && kind != unix.S_IFIFO {
			continue
		}
		if err := unix.Fchown(fd, int(u.UID), -1); err != nil {
			return fmt.Errorf("give stdio %d to user %d: %w", fd, u.UID, err)
		}
	}
	return nil
}

func tmpfsFlags(opts string) (uintptr, string) {
	fl := uintptr(unix.MS_NOSUID | unix.MS_NODEV)
	var data []string
	for _, o := range strings.Split(opts, ",") {
		switch o = strings.TrimSpace(o); o {
		case "", "rw":
		case "ro":
			fl |= unix.MS_RDONLY
		case "noexec":
			fl |= unix.MS_NOEXEC
		case "exec":
			fl &^= unix.MS_NOEXEC
		case "nosuid", "nodev":
		default:
			data = append(data, o)
		}
	}
	return fl, strings.Join(data, ",")
}

// lookPathIn resolves name against PATH from the container environment.
func lookPathIn(name string, env []string) (string, error) {
	if strings.Contains(name, "/") {
		return name, nil
	}
	path := "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "PATH="); ok {
			path = v
			break
		}
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("executable %q not found in container PATH", name)
}

// resolveBinary is retained for callers outside init.
func resolveBinary(name string) string {
	if p, err := lookPathIn(name, nil); err == nil {
		return p
	}
	return name
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// ─── overlay support probe ───────────────────────────────────────────────────

var (
	overlayProbeOnce sync.Once
	overlayOK        bool
)

// overlaySupported checks once whether overlayfs works on the state
// filesystem, so the daemon chooses copy mode up front instead of failing
// inside a container.
func overlaySupported() bool {
	overlayProbeOnce.Do(func() {
		_ = os.MkdirAll(filepath.Join(runBaseDir(), "overlays"), 0700)
		base, err := os.MkdirTemp(filepath.Join(runBaseDir(), "overlays"), ".ovprobe-")
		if err != nil {
			return
		}
		defer os.RemoveAll(base)
		for _, d := range []string{"l", "u", "w", "m"} {
			_ = os.Mkdir(filepath.Join(base, d), 0755)
		}
		opts := fmt.Sprintf("lowerdir=%s/l,upperdir=%s/u,workdir=%s/w", base, base, base)
		if err := unix.Mount("overlay", base+"/m", "overlay", 0, opts); err == nil {
			_ = unix.Unmount(base+"/m", unix.MNT_DETACH)
			overlayOK = true
		} else if errors.Is(err, unix.EPERM) && os.Getuid() != 0 {
			// Rootless: overlay is mounted from inside the user namespace, where
			// kernels ≥ 5.11 allow it. Assume support; init reports otherwise.
			overlayOK = true
		}
	})
	return overlayOK
}

func platformWslWarm() {
	fmt.Fprintln(os.Stderr, "wsl-warm is a Windows-only command (WSL2 VM warm-up)")
}

// platformWslEnsure is a no-op on Linux; station already runs natively here.
func platformWslEnsure() {
	fmt.Fprintln(os.Stderr, "wsl-ensure is a Windows-only command")
}

// platformSetupRootfs downloads the Alpine Linux mini rootfs (~3 MB gzipped).
// Alpine is a full BusyBox + apk environment and makes a good default rootfs.
func platformSetupRootfs(dest string) error {
	fmt.Printf("downloading Alpine Linux mini rootfs → %s/\n", dest)
	fmt.Printf("url: %s\n\n", alpineURL)

	resp, err := http.Get(alpineURL) //nolint:noctx
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	if err := os.MkdirAll(dest, 0755); err != nil {
		return fmt.Errorf("mkdir: %w", err)
	}

	gr, err := gzip.NewReader(resp.Body)
	if err != nil {
		return fmt.Errorf("gzip: %w", err)
	}
	defer gr.Close()

	destAbs, _ := filepath.Abs(dest)
	if err := applyTar(tar.NewReader(gr), destAbs); err != nil {
		return err
	}

	for _, d := range []string{"proc", "sys", "dev", "tmp", "run"} {
		_ = os.MkdirAll(filepath.Join(dest, d), 0755)
	}

	fmt.Println("extraction complete")
	fmt.Println("next steps:")
	fmt.Printf("  ./station run-fg %s /bin/sh\n", dest)
	fmt.Printf("  ./station run    %s /bin/sleep 30\n", dest)
	return nil
}
