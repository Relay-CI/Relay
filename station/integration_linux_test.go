//go:build linux

package main

// Real-kernel integration tests for the Station runtime.
//
// They create namespaces, cgroups, bridges and overlay mounts, so they run
// only as root with STATION_IT=1, in a disposable environment:
//
//	GOOS=linux go test -c -o station.test .
//	sudo STATION_IT=1 STATION_IT_SNAPSHOTS=/path/with/alpine+relay-bench ./station.test -test.v -test.run Integration
//
// STATION_IT_SNAPSHOTS must contain two snapshot directories: "alpine" (an
// Alpine minirootfs) and "relay-bench" (smoke-apps/bench-app as /app).
// The tests use private state, run and cgroup locations and never touch an
// existing Station installation.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	// The test binary is re-executed as container init.
	if isProxyRun() {
		runProxyDaemon()
		return
	}
	if isContainerInit() {
		containerInit()
		return
	}
	if isExecFinish() {
		runExecFinish()
		os.Exit(126)
	}
	code := m.Run()
	if itState != "" && itRunDir != "" {
		// Remove the bridges this run created and its private state.
		if removed, err := removeUnusedNetworks(); err != nil {
			fmt.Fprintf(os.Stderr, "network cleanup: %v (removed %v)\n", err, removed)
		}
		_ = exec.Command("rmdir", cgroupParent()).Run() // only if empty
		os.RemoveAll(itRunDir)
		os.RemoveAll(itState)
	}
	os.Exit(code)
}

func itSetup(t *testing.T) {
	t.Helper()
	if os.Getenv("STATION_IT") != "1" || os.Getuid() != 0 {
		t.Skip("integration test: needs root and STATION_IT=1")
	}
	snaps := os.Getenv("STATION_IT_SNAPSHOTS")
	if snaps == "" {
		t.Skip("STATION_IT_SNAPSHOTS not set")
	}
	itOnce.Do(func() {
		state, _ := os.MkdirTemp("", "station-it-state-")
		run, _ := os.MkdirTemp("/run", "station-it-run-")
		if state == "" || run == "" {
			itErr = fmt.Errorf("could not create test directories")
			return
		}
		itState, itRunDir = state, run
		os.Setenv("STATION_CGROUP_PARENT", "station-"+filepath.Base(state))
		os.Setenv("STATION_VOLUME_BASE", filepath.Join(state, "volumes"))
		os.Setenv("STATION_STATE_DIR", state)
		os.Setenv("STATION_RUN_DIR", run)
		_ = os.MkdirAll(snapshotStore(), 0755)
		for _, name := range []string{"alpine", "relay-bench"} {
			src := filepath.Join(snaps, name)
			if out, err := exec.Command("cp", "-a", src, snapshotPath(name)).CombinedOutput(); err != nil {
				itErr = fmt.Errorf("copy snapshot %s: %v %s", name, err, out)
				return
			}
		}
	})
	if itErr != nil {
		t.Fatal(itErr)
	}
}

var (
	itState, itRunDir string
	itOnce            sync.Once
	itErr             error
)

func itRun(t *testing.T, req daemonRunContainerReq) *daemonRunContainerResp {
	t.Helper()
	if req.App == "" {
		req.App = fmt.Sprintf("it-%s-%d", strings.ToLower(strings.ReplaceAll(t.Name(), "/", "-")), time.Now().UnixNano()%100000)
	}
	resp, err := runContainerForDaemon(req)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	t.Cleanup(func() { itStop(req.App) })
	return resp
}

func itStop(app string) {
	var wg sync.WaitGroup
	for _, rec := range allRecords() {
		if rec.App == app {
			wg.Add(1)
			go func(r *ContainerRecord) { defer wg.Done(); stopContainerRecord(r) }(rec)
		}
	}
	wg.Wait()
}

func sh(script string) []string { return []string{"/bin/sh", "-c", script} }

// waitLog waits until the container log contains marker.
func waitLog(t *testing.T, id, marker string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var b []byte
	for time.Now().Before(deadline) {
		b, _ = os.ReadFile(logPath(id))
		if strings.Contains(string(b), marker) {
			return string(b)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("log of %s never contained %q:\n%s", id, marker, b)
	return ""
}

func TestIntegrationHTTPAppReadyAndServes(t *testing.T) {
	itSetup(t)
	r := itRun(t, daemonRunContainerReq{Image: "relay-bench", Env: []string{"APP_VERSION=it1"}})
	res := waitReady(context.Background(), waitReadyReq{ID: r.ID, Path: "/", Strict: true, TimeoutMS: 10000, Expect: "version=it1"})
	if !res.Ready {
		t.Fatalf("not ready: %+v", res)
	}
	resp, err := http.Get(fmt.Sprintf("http://%s:%d/", r.IP, r.Port))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestIntegrationDefaultIsolation(t *testing.T) {
	itSetup(t)
	r := itRun(t, daemonRunContainerReq{Image: "alpine", Command: sh(`
grep -E "CapEff|NoNewPrivs|Seccomp:" /proc/self/status
mount -t tmpfs none /mnt 2>/dev/null && echo MOUNT_ALLOWED
unshare -U true 2>/dev/null && echo USERNS_ALLOWED
mknod /tmp/sda b 8 0 2>/dev/null && echo MKNOD_ALLOWED
echo 1 > /proc/sys/kernel/sysrq 2>/dev/null && echo PROCSYS_WRITABLE
ls /dev | tr '\n' ' '; echo
echo DONE; sleep 30`)})
	out := waitLog(t, r.ID, "DONE", 5*time.Second)
	for _, bad := range []string{"MOUNT_ALLOWED", "USERNS_ALLOWED", "MKNOD_ALLOWED", "PROCSYS_WRITABLE", "sda", "kmsg", "mem "} {
		if strings.Contains(out, bad) {
			t.Errorf("isolation failure %q:\n%s", bad, out)
		}
	}
	for _, want := range []string{"CapEff:\t00000000a00405fb", "NoNewPrivs:\t1", "Seccomp:\t2"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
}

func TestIntegrationMemoryLimitOOM(t *testing.T) {
	itSetup(t)
	r := itRun(t, daemonRunContainerReq{Image: "alpine", Memory: "32m", Command: sh(`echo START; x=$(head -c 200000000 /dev/zero | tr '\0' a); echo SURVIVED`)})
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if st, err := cgroupReadStats(r.ID); err == nil && st.MemoryPeak > 32<<20+1<<20 {
			t.Fatalf("memory peak %d exceeded the 32 MiB limit", st.MemoryPeak)
		}
		if m := registryGet(r.ID); m != nil {
			m.mu.Lock()
			kills := m.rec.OOMKills
			m.mu.Unlock()
			if kills > 0 {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	b, _ := os.ReadFile(logPath(r.ID))
	t.Fatalf("no OOM kill recorded; log:\n%s", b)
}

func TestIntegrationPidsLimit(t *testing.T) {
	itSetup(t)
	r := itRun(t, daemonRunContainerReq{Image: "alpine", PidsLimit: 20, Command: sh(`( i=0; while [ $i -lt 100 ]; do sleep 30 & i=$((i+1)); done ) 2>/dev/null; echo SPAWNED; sleep 30`)})
	waitLog(t, r.ID, "SPAWNED", 10*time.Second)
	st, err := cgroupReadStats(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st.PidsCurrent > 20 {
		t.Fatalf("pids.current %d exceeds the limit of 20", st.PidsCurrent)
	}
	if st.PidsMax != 20 {
		t.Fatalf("pids.max = %d", st.PidsMax)
	}
}

func TestIntegrationCPULimit(t *testing.T) {
	itSetup(t)
	r := itRun(t, daemonRunContainerReq{Image: "alpine", CPUs: "0.25", Command: sh(`while :; do :; done`)})
	time.Sleep(100 * time.Millisecond)
	a, _ := cgroupReadStats(r.ID)
	time.Sleep(2 * time.Second)
	b, _ := cgroupReadStats(r.ID)
	used := float64(b.CPUUsageUSec-a.CPUUsageUSec) / 2e6 // CPUs used
	if used > 0.35 {
		t.Fatalf("container used %.2f CPUs with a 0.25 limit", used)
	}
	if used < 0.1 {
		t.Fatalf("container used only %.2f CPUs; busy loop not running?", used)
	}
	t.Logf("cpu limit 0.25 → measured %.3f CPUs", used)
}

func TestIntegrationReadOnlyRootfsAndTmpfs(t *testing.T) {
	itSetup(t)
	r := itRun(t, daemonRunContainerReq{Image: "alpine", ReadOnly: true, Tmpfs: []string{"/tmp:size=8m"}, Command: sh(`
touch /rootfile 2>/dev/null && echo ROOT_WRITABLE
touch /tmp/ok && echo TMP_OK
echo DONE; sleep 30`)})
	out := waitLog(t, r.ID, "DONE", 5*time.Second)
	if strings.Contains(out, "ROOT_WRITABLE") || !strings.Contains(out, "TMP_OK") {
		t.Fatalf("read-only rootfs/tmpfs wrong:\n%s", out)
	}
}

func TestIntegrationNonRootUser(t *testing.T) {
	itSetup(t)
	r := itRun(t, daemonRunContainerReq{Image: "alpine", User: "nobody", Command: sh(`id -u; grep CapEff /proc/self/status; echo DONE; sleep 30`)})
	out := waitLog(t, r.ID, "DONE", 5*time.Second)
	if !strings.Contains(out, "65534") || !strings.Contains(out, "CapEff:\t0000000000000000") {
		t.Fatalf("non-root user not applied:\n%s", out)
	}
}

// A malicious image whose /etc points at the host's /etc must not be able to
// make Station write to the host.
// nginx opens /dev/stderr by name, which fails when only root may open the log.
func TestIntegrationNonRootUserOpensStdio(t *testing.T) {
	itSetup(t)
	r := itRun(t, daemonRunContainerReq{Image: "alpine", User: "nobody", Command: sh(`echo first; echo to-out >> /dev/stdout && echo to-err >> /dev/stderr && echo DONE; sleep 30`)})
	out := waitLog(t, r.ID, "DONE", 5*time.Second)
	for _, want := range []string{"first", "to-out", "to-err"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in log:\n%s", want, out)
		}
	}
}

func TestIntegrationSymlinkImageCannotTouchHost(t *testing.T) {
	itSetup(t)
	evil := snapshotPath("evil-symlink")
	_ = os.RemoveAll(evil)
	if out, err := exec.Command("cp", "-a", snapshotPath("alpine"), evil).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	defer os.RemoveAll(evil)
	canary := filepath.Join(t.TempDir(), "canary")
	_ = os.MkdirAll(canary, 0755)
	_ = os.RemoveAll(filepath.Join(evil, "etc"))
	if err := os.Symlink(canary, filepath.Join(evil, "etc")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(canary, filepath.Join(evil, "data")); err != nil {
		t.Fatal(err)
	}
	vol := t.TempDir()
	app := "it-evil"
	_, err := runContainerForDaemon(daemonRunContainerReq{App: app, Image: "evil-symlink", Volumes: []string{vol + ":/data"}, Command: sh("sleep 30")})
	t.Cleanup(func() { itStop(app) })
	if err != nil {
		t.Logf("container refused to start (acceptable): %v", err)
	}
	entries, _ := os.ReadDir(canary)
	if len(entries) != 0 {
		t.Fatalf("host directory was modified through an image symlink: %v", entries)
	}
}

func TestIntegrationStartFailureIsSynchronous(t *testing.T) {
	itSetup(t)
	_, err := runContainerForDaemon(daemonRunContainerReq{App: "it-badcmd", Image: "alpine", Command: []string{"/no/such/binary"}})
	if err == nil {
		itStop("it-badcmd")
		t.Fatal("expected an error for a missing executable")
	}
	if !strings.Contains(err.Error(), "no such file") && !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unhelpful error: %v", err)
	}
	if len(cgroupPIDs("")) > 0 {
		t.Log("note: parent cgroup has processes")
	}
}

func TestIntegrationRestartPolicyAndBackoff(t *testing.T) {
	itSetup(t)
	r := itRun(t, daemonRunContainerReq{Image: "alpine", Restart: "on-failure", Command: sh(`echo RUN; exit 3`)})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if m := registryGet(r.ID); m != nil {
			m.mu.Lock()
			n := m.rec.Restarts
			m.mu.Unlock()
			if n >= 2 {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("container was not restarted twice within 5s")
}

func TestIntegrationReadoptAfterDaemonRestart(t *testing.T) {
	itSetup(t)
	r := itRun(t, daemonRunContainerReq{Image: "relay-bench"})
	if res := waitReady(context.Background(), waitReadyReq{ID: r.ID, Path: "/", TimeoutMS: 10000}); !res.Ready {
		t.Fatalf("not ready: %+v", res)
	}
	// Simulate a daemon crash: forget supervision state, keep the process.
	registry.Lock()
	delete(registry.byID, r.ID)
	registry.Unlock()
	reconcileOnStart()
	m := registryGet(r.ID)
	if m == nil {
		t.Fatal("container not re-adopted")
	}
	if m.rec.PID != r.PID || m.rec.Restarts != 0 {
		t.Fatalf("healthy container was restarted: pid %d→%d restarts %d", r.PID, m.rec.PID, m.rec.Restarts)
	}
}

func TestIntegrationNetworkIsolation(t *testing.T) {
	itSetup(t)
	srv := itRun(t, daemonRunContainerReq{Image: "relay-bench", Network: "it-net-a", Port: 8080})
	if res := waitReady(context.Background(), waitReadyReq{ID: srv.ID, TimeoutMS: 5000}); !res.Ready {
		t.Fatalf("server not ready: %+v", res)
	}
	probe := func(network string) string {
		r := itRun(t, daemonRunContainerReq{Image: "alpine", Network: network, Command: sh(fmt.Sprintf(`wget -q -T 1 -O - http://%s:8080/ 2>&1 && echo REACHED || echo BLOCKED; sleep 30`, srv.IP))})
		out := waitLog(t, r.ID, "ED", 5*time.Second)
		return out
	}
	if out := probe("it-net-a"); !strings.Contains(out, "REACHED") {
		t.Fatalf("same-network container could not reach the server:\n%s", out)
	}
	if out := probe("it-net-b"); !strings.Contains(out, "BLOCKED") {
		t.Fatalf("container on another network reached the server:\n%s", out)
	}
	if out := probe(""); !strings.Contains(out, "BLOCKED") {
		t.Fatalf("container on the default network reached the server:\n%s", out)
	}
}

func TestIntegrationStopCleansUp(t *testing.T) {
	itSetup(t)
	app := "it-cleanup"
	r, err := runContainerForDaemon(daemonRunContainerReq{App: app, Image: "relay-bench"})
	if err != nil {
		t.Fatal(err)
	}
	itStop(app)
	for _, p := range []string{cgroupPath(r.ID), overlayBasePath(r.ID), containerDir(r.ID), filepath.Join(runBaseDir(), "etc", r.ID)} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("left behind: %s", p)
		}
	}
	mounts, _ := os.ReadFile("/proc/self/mountinfo")
	if strings.Contains(string(mounts), r.ID) {
		t.Errorf("host mount table references %s", r.ID)
	}
	if pidAlive(r.PID) {
		t.Errorf("process %d still alive", r.PID)
	}
}

func TestIntegrationConcurrentRuns(t *testing.T) {
	itSetup(t)
	const n = 20
	var wg sync.WaitGroup
	ips := sync.Map{}
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			app := fmt.Sprintf("it-conc-%d", i)
			r, err := runContainerForDaemon(daemonRunContainerReq{App: app, Image: "relay-bench", Env: []string{fmt.Sprintf("APP_VERSION=c%d", i)}})
			if err != nil {
				errs <- err
				return
			}
			defer itStop(app)
			if _, dup := ips.LoadOrStore(r.IP, app); dup {
				errs <- fmt.Errorf("duplicate IP %s", r.IP)
			}
			res := waitReady(context.Background(), waitReadyReq{ID: r.ID, Path: "/", Strict: true, TimeoutMS: 15000, Expect: fmt.Sprintf("version=c%d", i)})
			if !res.Ready {
				errs <- fmt.Errorf("%s not ready: %+v", app, res)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestIntegrationStatsJSON(t *testing.T) {
	itSetup(t)
	r := itRun(t, daemonRunContainerReq{Image: "relay-bench", Memory: "128m", CPUs: "0.5"})
	stats := collectStats("")
	var found bool
	for _, s := range stats {
		if s.ID == r.ID {
			found = true
			if s.Cgroup == nil || s.Cgroup.MemoryMax != 128<<20 || s.Limits.CPUs != 0.5 {
				b, _ := json.Marshal(s)
				t.Fatalf("stats incomplete: %s", b)
			}
		}
	}
	if !found {
		t.Fatal("container missing from stats")
	}
}

func TestIntegrationExecIsConfined(t *testing.T) {
	itSetup(t)
	r := itRun(t, daemonRunContainerReq{Image: "alpine", Memory: "64m", User: "nobody", Command: sh("sleep 60")})
	rec, err := loadRecord(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	var out, errb strings.Builder
	code, err := execInContainer(rec, sh(`id -u; grep -E "CapEff|CapBnd|NoNewPrivs|Seccomp:" /proc/self/status; cat /proc/self/cgroup; ls /proc | grep -c "^[0-9]"; mount -t tmpfs x /mnt 2>/dev/null && echo MOUNTED; exit 7`), strings.NewReader(""), &out, &errb)
	if err != nil {
		t.Fatalf("exec: %v (%s)", err, errb.String())
	}
	if code != 7 {
		t.Fatalf("exit code %d, want 7; stderr=%s", code, errb.String())
	}
	o := out.String()
	for _, want := range []string{"65534", "CapEff:\t0000000000000000", "NoNewPrivs:\t1", "Seccomp:\t2", "0::/"} {
		if !strings.Contains(o, want) {
			t.Errorf("exec output missing %q:\n%s", want, o)
		}
	}
	if strings.Contains(o, "MOUNTED") {
		t.Errorf("exec could mount:\n%s", o)
	}
	// Default caps for a root exec match the container's.
	r2 := itRun(t, daemonRunContainerReq{Image: "alpine", Command: sh("sleep 60")})
	rec2, _ := loadRecord(r2.ID)
	out.Reset()
	if _, err := execInContainer(rec2, sh(`grep CapBnd /proc/self/status`), strings.NewReader(""), &out, &errb); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "CapBnd:\t00000000a00405fb") {
		t.Errorf("root exec bounding set: %s", out.String())
	}
}

func TestIntegrationPublishRelaysToBridgeContainer(t *testing.T) {
	itSetup(t)
	initPublishPool(2)
	time.Sleep(50 * time.Millisecond)
	r := itRun(t, daemonRunContainerReq{Image: "relay-bench", Env: []string{"APP_VERSION=pub"}, Network: "it-pub", Port: 8080, Publish: true})
	if r.HostPort == 0 {
		t.Fatal("no host port")
	}
	if res := waitReady(context.Background(), waitReadyReq{ID: r.ID, Path: "/", TimeoutMS: 5000}); !res.Ready {
		t.Fatalf("not ready: %+v", res)
	}
	get := func() (string, error) {
		resp, err := (&http.Client{Timeout: 2 * time.Second}).Get(fmt.Sprintf("http://127.0.0.1:%d/", r.HostPort))
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		b := make([]byte, 128)
		n, _ := resp.Body.Read(b)
		return string(b[:n]), nil
	}
	body, err := get()
	if err != nil || !strings.Contains(body, "version=pub") {
		t.Fatalf("published port: %q %v", body, err)
	}
	itStop(mustApp(t, r.ID))
	if _, err := get(); err == nil {
		t.Fatal("published port still relays after stop")
	}
}

func mustApp(t *testing.T, id string) string {
	for _, rec := range allRecords() {
		if rec.ID == id {
			return rec.App
		}
	}
	t.Fatalf("no record %s", id)
	return ""
}
