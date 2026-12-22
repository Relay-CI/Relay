//go:build linux

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// `station exec` runs a command inside a running container with the same
// confinement as the container's own processes:
//
//   - nsenter is started directly inside the container's cgroup
//     (CLONE_INTO_CGROUP), so the command counts against the container's
//     memory, CPU and pids limits and dies with it.
//   - It joins the mount, UTS, IPC, PID, cgroup and (for bridge containers)
//     network namespaces, and chroots into the container root.
//   - Instead of the user's command, nsenter runs this Station binary as a
//     finisher, passed as an inherited file descriptor. The finisher applies
//     the container's user, capability sets, no_new_privs and seccomp filter
//     with a clean environment, then execs the command.
//
// A Go process cannot setns(CLONE_NEWNS) itself because the Go runtime is
// multithreaded, so nsenter(1) does the namespace entry.

const execFinishMagic = "__station_exec_finish__"

// execSpec is sent to the finisher on fd 3.
type execSpec struct {
	AppArmor   string   `json:"apparmor,omitempty"`
	Args       []string `json:"args"`
	Env        []string `json:"env"`
	Cwd        string   `json:"cwd"`
	User       string   `json:"user,omitempty"`
	Caps       []string `json:"caps"`
	NoNewPrivs bool     `json:"no_new_privs"`
	Seccomp    bool     `json:"seccomp"`
}

func isExecFinish() bool { return len(os.Args) > 1 && os.Args[1] == execFinishMagic }

func nsenterPath() (string, error) {
	// Fixed locations first: searching PATH is slow on WSL2, where it
	// includes dozens of Windows directories mounted over 9P.
	for _, p := range []string{"/usr/bin/nsenter", "/bin/nsenter", "/usr/sbin/nsenter", "/sbin/nsenter"} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	p, err := exec.LookPath("nsenter")
	if err != nil {
		return "", fmt.Errorf("nsenter not found (install util-linux): %w", err)
	}
	return p, nil
}

func platformExec(rec *ContainerRecord, shellArgs []string) error {
	code, err := execInContainer(rec, shellArgs, os.Stdin, os.Stdout, os.Stderr)
	if err != nil {
		return err
	}
	os.Exit(code)
	return nil
}

// execInContainer runs args inside rec and returns the command's exit code.
func execInContainer(rec *ContainerRecord, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if rec.ExitCode != nil || !pidAlive(rec.PID) || (rec.Cgroup && !slices.Contains(cgroupPIDs(rec.ID), rec.PID)) {
		return -1, fmt.Errorf("container %s is not running (pid %d)", rec.ID, rec.PID)
	}
	nsenter, err := nsenterPath()
	if err != nil {
		return -1, err
	}
	if len(args) == 0 {
		args = []string{"/bin/sh"}
	}
	caps, err := effectiveCaps(rec.CapDrop, rec.CapAdd)
	if err != nil {
		return -1, err
	}
	cwd := strings.TrimSpace(rec.ContainerCwd)
	if cwd == "" {
		cwd = "/"
	} else if cwd[0] != '/' {
		cwd = "/" + cwd
	}
	spec := execSpec{
		Args: args,
		Env:  containerEnv(rec),
		Cwd:  cwd,
		User: rec.User, AppArmor: rec.AppArmor,
		Caps:       caps,
		NoNewPrivs: !rec.AllowPrivEsc,
		Seccomp:    true,
	}

	self, err := os.Open("/proc/self/exe")
	if err != nil {
		return -1, fmt.Errorf("open station binary: %w", err)
	}
	defer self.Close()
	specR, specW, err := os.Pipe()
	if err != nil {
		return -1, err
	}
	defer specR.Close()

	nsArgs := []string{
		fmt.Sprintf("--target=%d", rec.PID),
		"--mount", "--uts", "--ipc", "--pid",
	}
	if rec.NetMode == "bridge" || rec.NetMode == "none" {
		nsArgs = append(nsArgs, "--net")
	}
	var cgFD = -1
	if rec.Cgroup {
		nsArgs = append(nsArgs, "--cgroup")
		fd, err := unix.Open(cgroupPath(rec.ID), unix.O_DIRECTORY|unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			specW.Close()
			return -1, fmt.Errorf("open container cgroup: %w", err)
		}
		cgFD = fd
		defer unix.Close(cgFD)
	}
	// fd 3 = spec pipe, fd 4 = station binary. nsenter keeps inherited fds
	// open across its exec, so the finisher can be run as /proc/self/fd/4
	// from inside the container's mount namespace.
	nsArgs = append(nsArgs,
		fmt.Sprintf("--root=/proc/%d/root", rec.PID),
		"--wd=/",
		"--", "/proc/self/fd/4", execFinishMagic)

	cmd := exec.Command(nsenter, nsArgs...)
	cmd.Env = []string{} // the finisher sets the container environment
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	cmd.ExtraFiles = []*os.File{specR, self}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if cgFD >= 0 {
		cmd.SysProcAttr.UseCgroupFD = true
		cmd.SysProcAttr.CgroupFD = cgFD
	}
	if err := cmd.Start(); err != nil {
		specW.Close()
		return -1, fmt.Errorf("start exec: %w", err)
	}
	specR.Close()
	if err := json.NewEncoder(specW).Encode(spec); err != nil {
		specW.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return -1, fmt.Errorf("send exec spec: %w", err)
	}
	specW.Close()

	// The terminal delivers ^C to the whole foreground group; let the
	// command decide what to do with it and report its status.
	signal.Ignore(syscall.SIGINT, syscall.SIGQUIT)
	defer signal.Reset(syscall.SIGINT, syscall.SIGQUIT)
	err = cmd.Wait()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal()), nil
		}
		return ee.ExitCode(), nil
	}
	if err != nil {
		return -1, err
	}
	return 0, nil
}

// runExecFinish runs inside the container's namespaces and root: confine
// this process like the container's own, then exec the command.
func runExecFinish() {
	// Seccomp and capability state are per OS thread through execve.
	runtime.LockOSThread()
	fail := func(format string, a ...any) {
		fmt.Fprintf(os.Stderr, "station exec: "+format+"\n", a...)
		os.Exit(126)
	}
	f := os.NewFile(3, "exec-spec")
	var spec execSpec
	if err := json.NewDecoder(f).Decode(&spec); err != nil {
		fail("read spec: %v", err)
	}
	f.Close()
	_ = unix.Close(4) // the station binary must not leak into the container
	if len(spec.Args) == 0 {
		fail("no command")
	}
	s := &initSpec{AppArmor: spec.AppArmor, Args: spec.Args, Env: spec.Env, User: spec.User, Caps: spec.Caps, NoNewPrivs: spec.NoNewPrivs, Seccomp: spec.Seccomp}
	if err := initFinalize(s); err != nil {
		fail("%v", err)
	}
	if err := os.Chdir(spec.Cwd); err != nil {
		_ = os.Chdir("/")
	}
	path, err := lookPathIn(s.Args[0], s.Env)
	if err != nil {
		fmt.Fprintf(os.Stderr, "station exec: %s: %v\n", s.Args[0], err)
		os.Exit(127)
	}
	if err := unix.Exec(path, s.Args, s.Env); err != nil {
		fmt.Fprintf(os.Stderr, "station exec: %s: %v\n", path, err)
		os.Exit(126)
	}
}
