package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var stationBuildMu sync.Mutex

// runCommandCaptured executes cmd with stdout/stderr redirected to a temporary
// file instead of anonymous pipes. Detached station subprocesses on Windows can
// keep pipe handles open after the launcher exits, which makes CombinedOutput
// hang even though the container/proxy has already started.
func runCommandCaptured(cmd *exec.Cmd) ([]byte, error) {
	f, err := os.CreateTemp("", "relay-cmd-*.log")
	if err != nil {
		return nil, err
	}
	path := f.Name()
	defer func() {
		_ = f.Close()
		_ = os.Remove(path)
	}()

	cmd.Stdout = f
	cmd.Stderr = f
	runErr := cmd.Run()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(f)
	if readErr != nil {
		return data, readErr
	}
	return data, runErr
}

// ─── WSL2 keep-alive ─────────────────────────────────────────────────────────

var wslKeepAliveOnce sync.Once

// startWSLKeepAlive runs a background goroutine that pings the WSL2 distro
// every 20 seconds so the Hyper-V VM stays running between deploys.
// Docker does the same thing with the docker-desktop distro.
// Without this, the first wsl.exe call after an idle period takes 10–30 s to
// cold-boot the VM, which shows up as the long "[build] delegating to WSL2"
// pause at the start of every deploy.
func startWSLKeepAlive(distro string) {
	wslKeepAliveOnce.Do(func() {
		go func() {
			for {
				time.Sleep(20 * time.Second)
				c := exec.Command("wsl.exe", "-d", distro, "--", "true")
				setCmdHideWindow(c)
				_ = c.Run()
			}
		}()
	})
}

func stationBuildStepTimeout() time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(os.Getenv("RELAY_STATION_BUILD_STEP_TIMEOUT_SECONDS")))
	if err != nil || secs <= 0 {
		secs = 900
	}
	return time.Duration(secs) * time.Second
}

func runLoggedCommandWithTimeout(dir string, logw io.Writer, timeout time.Duration, label, bin string, args ...string) error {
	return runLoggedCommandWithContext(context.Background(), dir, logw, timeout, label, bin, args...)
}

func configureStationBuild(cmd *exec.Cmd) {
	if runtime.GOOS != "linux" {
		return
	}
	cmd.Env = cmd.Environ()
	if os.Getenv("STATION_BUILD_NETWORK") == "" {
		cmd.Env = append(cmd.Env, "STATION_BUILD_NETWORK=bridge")
	}
	if os.Getenv("STATION_BUILD_FORWARD") == "" {
		cmd.Env = append(cmd.Env, "STATION_BUILD_FORWARD=auto")
	}
	if mem := strings.TrimSpace(os.Getenv("RELAY_BUILD_MEMORY_LIMIT")); mem != "" && os.Getenv("STATION_BUILD_MEMORY_LIMIT") == "" {
		cmd.Env = append(cmd.Env, "STATION_BUILD_MEMORY_LIMIT="+mem)
	}
}

func runLoggedCommandWithContext(ctx context.Context, dir string, logw io.Writer, timeout time.Duration, label, bin string, args ...string) error {
	// cancelTail signals the tail goroutine to drain and stop.
	tailCtx, cancelTail := context.WithCancel(context.Background())
	defer cancelTail()

	// Write output to a temp file instead of a pipe so that grandchild
	// processes that inherit the fd don't block cmd.Wait().  Piping directly
	// to logw causes a hang on Linux (same root cause as the Windows fix in
	// runCommandCaptured): detached subprocesses spawned by station keep the
	// write-end of the pipe alive after the parent exits, so the copy goroutine
	// inside cmd.Wait() never returns.
	f, err := os.CreateTemp("", "relay-cmd-*.log")
	if err != nil {
		return err
	}
	tmpPath := f.Name()
	defer func() {
		_ = f.Close()
		_ = os.Remove(tmpPath)
	}()

	// Use plain exec.Command (not CommandContext) so we control exactly when
	// and how the process and its children are killed.
	cmd := exec.Command(bin, args...)
	setCmdHideWindow(cmd)
	// On Linux: put station in its own process group so the timeout can kill
	// the entire tree (build containers, containerd, etc.), not just the leader.
	setLongRunCmdAttrs(cmd)
	cmd.Dir = dir
	build := len(args) > 0 && args[0] == "build-dockerfile"
	if build {
		configureStationBuild(cmd)
	}
	cmd.Stdout = f
	cmd.Stderr = f

	if err := cmd.Start(); err != nil {
		return err
	}

	// Tail the temp file into logw while the command runs so callers see live
	// output.  The goroutine stops once tailCtx is cancelled and drains any
	// remaining bytes.
	tailDone := make(chan struct{})
	go func() {
		defer close(tailDone)
		tr, err := os.Open(tmpPath)
		if err != nil {
			return
		}
		defer tr.Close()
		buf := make([]byte, 8192)
		for {
			n, _ := tr.Read(buf)
			if n > 0 {
				_, _ = logw.Write(buf[:n])
				continue
			}
			select {
			case <-tailCtx.Done():
				_, _ = io.Copy(logw, tr)
				return
			default:
				time.Sleep(50 * time.Millisecond)
			}
		}
	}()

	// Wait for the process or the timeout, whichever comes first.
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var runErr error
	stop := func() error {
		if build && runtime.GOOS == "linux" {
			// Give Station time to release its temporary bridge and firewall rules.
			_ = cmd.Process.Signal(syscall.SIGTERM)
			select {
			case err := <-waitDone:
				return err
			case <-time.After(20 * time.Second):
			}
		}
		killLongRunCmd(cmd)
		return <-waitDone
	}
	timedOut := false
	select {
	case runErr = <-waitDone:
		// Process exited normally (success or error).
	case <-timer.C:
		timedOut = true
		fmt.Fprintf(logw, "[build] %s timed out after %s, killing build\n", label, timeout)
		// Kill the entire process group (Linux) or the process (Windows) so
		// build containers and their children don't linger.
		runErr = stop()
	case <-ctx.Done():
		fmt.Fprintf(logw, "[build] %s cancelled\n", label)
		runErr = stop()
	}

	cancelTail() // signal the tail goroutine to drain and stop
	<-tailDone   // wait for it to flush remaining output

	if timedOut {
		return fmt.Errorf("%s timed out after %s", label, timeout)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return runErr
}

// winToWSLPath converts a Windows absolute path to the /mnt/X form used inside
// WSL2 (e.g. C:\foo\bar → /mnt/c/foo/bar).
func winToWSLPath(p string) string {
	if len(p) >= 2 && p[1] == ':' {
		drive := strings.ToLower(string(p[0]))
		rest := strings.ReplaceAll(p[2:], "\\", "/")
		return "/mnt/" + drive + rest
	}
	return strings.ReplaceAll(p, "\\", "/")
}

// shqSimple wraps s in single quotes for safe POSIX shell interpolation.
func shqSimple(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// wslBuildDirFromBreadcrumb reads the .wsl-build-dir breadcrumb that
// BuildDockerfile writes to buildDir, returning the WSL2-internal path.
func wslBuildDirFromBreadcrumb(buildDir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(buildDir, ".wsl-build-dir"))
	if err != nil {
		return "", err
	}
	dir := strings.TrimSpace(string(data))
	if dir == "" {
		return "", fmt.Errorf("empty wsl-build-dir breadcrumb")
	}
	return dir, nil
}

// wslSaveSnapshot runs `station snapshot save` inside WSL2 so the snapshot
// is created by hardlinks within ext4 — effectively instant.
func wslSaveSnapshot(distro, snapshotName, wslBuildDir string, logw io.Writer) error {
	fmt.Fprintf(logw, "[station] saving snapshot in WSL2 filesystem...\n")
	// Remove any existing WSL2-side snapshot first (station save refuses to overwrite).
	// The store belongs to root.
	rmCmd := exec.Command("wsl.exe", "-d", distro, "-u", "root", "-e", "sh", "-c",
		"rm -rf \"$(/usr/local/bin/station storage path)\"/snapshots/"+shqSimple(snapshotName))
	setCmdHideWindow(rmCmd)
	_ = rmCmd.Run()
	return runLoggedCommandWithTimeout(
		"",
		logw,
		stationBuildStepTimeout(),
		"station snapshot save",
		"wsl.exe",
		"-d", distro, "-u", "root", "-e",
		"/usr/local/bin/station", "snapshot", "save", snapshotName, wslBuildDir,
	)
}

// wslWriteWindowsManifestStub creates a minimal Windows-side snapshot
// directory containing only the manifest JSON.  This lets loadStationManifest
// work without a full Windows-side rootfs copy.
func wslWriteWindowsManifestStub(snapshotName, buildDir string) error {
	manifestData, err := os.ReadFile(filepath.Join(buildDir, "station-manifest.json"))
	if err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}
	winSnapDir := stationSnapshotDir(snapshotName)
	_ = os.RemoveAll(winSnapDir)
	if err := os.MkdirAll(winSnapDir, 0755); err != nil {
		return fmt.Errorf("mkdir: %w", err)
	}
	return os.WriteFile(filepath.Join(winSnapDir, "station-manifest.json"), manifestData, 0644)
}

// syncSnapshotToWSL2 copies the named snapshot from the Windows store into
// WSL2's own snapshot directory so containers can start
// from native ext4 instead of the slow /mnt/c/ 9P path.
// It is best-effort; failures are logged but do not abort the deploy.
// Used as the slow fallback when the WSL2-native fast path is unavailable.
func syncSnapshotToWSL2(distro, snapshotName string, logw io.Writer) {
	winSnapDir := stationSnapshotDir(snapshotName)
	wslSrc := winToWSLPath(winSnapDir)
	fmt.Fprintf(logw, "[station] syncing snapshot to WSL2 filesystem...\n")
	shellCmd := "store=$(/usr/local/bin/station storage path)/snapshots; dst=$store/" + shqSimple(snapshotName) +
		`; rm -rf "$dst" && mkdir -p "$store" && cp -a ` + shqSimple(wslSrc) + ` "$dst"`
	if err := runLoggedCommandWithTimeout(
		"",
		logw,
		stationBuildStepTimeout(),
		"WSL2 snapshot sync",
		"wsl.exe",
		"-d", distro, "-u", "root", "-e", "sh", "-c", shellCmd,
	); err != nil {
		fmt.Fprintf(logw, "[station] warn: WSL2 snapshot sync failed: %v\n", err)
	}
}

type stationManifest struct {
	Cmd        []string          `json:"cmd"`
	Entrypoint []string          `json:"entrypoint,omitempty"`
	Env        map[string]string `json:"env"`
	Port       int               `json:"port"`
	WorkDir    string            `json:"workdir"`
}

type stationContainerRecord struct {
	DaemonManaged bool      `json:"daemon_managed,omitempty"`
	ID            string    `json:"id"`
	App           string    `json:"app"`
	PID           int       `json:"pid"`
	Port          int       `json:"port"`
	NetMode       string    `json:"net_mode,omitempty"`
	IP            string    `json:"ip,omitempty"`
	Image         string    `json:"image,omitempty"`
	Started       time.Time `json:"started"`
}

type stationProxyRecord struct {
	DaemonManaged bool   `json:"-"`
	App           string `json:"app"`
	ProxyPort     int    `json:"proxy_port"`
	PID           int    `json:"pid,omitempty"`
}

type StationRuntime struct{}

func stationBinaryName() string {
	if runtime.GOOS == "windows" {
		return "station.exe"
	}
	return "station"
}

func stationBinaryCandidates() []string {
	if runtime.GOOS == "windows" {
		return []string{"station.exe", "vessel.exe"}
	}
	return []string{"station", "vessel"}
}

// stationStateBaseDir finds the directory Station uses: STATION_STATE_DIR, or
// the persistent default once it is in use, or an older directory whose data
// has not been migrated. Same rule as resolveStateDir in station/storage.go.
func stationStateBaseDir() string {
	if d := strings.TrimSpace(os.Getenv("STATION_STATE_DIR")); d != "" {
		return d
	}
	target := stationDefaultStateDir()
	if fileExists(filepath.Join(target, "layout.json")) {
		return target
	}
	old := []string{filepath.Join(os.TempDir(), "relay-native")}
	if runtime.GOOS != "windows" {
		old = append(old, "/tmp/relay-native")
	}
	for _, dir := range old {
		for _, name := range []string{"volumes", "snapshots", "containers", "proxies", "oci-cache", "workdirs"} {
			if entries, _ := os.ReadDir(filepath.Join(dir, name)); len(entries) > 0 {
				return dir
			}
		}
	}
	return target
}

func stationDefaultStateDir() string {
	if runtime.GOOS == "linux" {
		if os.Getuid() == 0 {
			return "/var/lib/relay/station"
		}
		if d := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(d) {
			return filepath.Join(d, "relay", "station")
		}
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, ".local", "state", "relay", "station")
		}
	} else if d, err := os.UserCacheDir(); err == nil && filepath.IsAbs(d) {
		if home, err := os.UserHomeDir(); err == nil && strings.HasSuffix(d, filepath.Join("Library", "Caches")) {
			d = filepath.Join(home, "Library", "Application Support")
		}
		return filepath.Join(d, "Relay", "Station")
	}
	return filepath.Join(os.TempDir(), "relay-native")
}

// migrateStationHostState moves this host's records out of the temporary
// directory. Inside Linux and WSL2 the Station daemon does this itself.
func migrateStationHostState() {
	if runtime.GOOS != "windows" || strings.TrimSpace(os.Getenv("STATION_STATE_DIR")) != "" || fileExists(filepath.Join(stationDefaultStateDir(), "layout.json")) {
		return
	}
	bin, err := ensurestationBinary()
	if err != nil {
		return // Station is not installed
	}
	if out, err := stationExec(bin, "storage", "migrate", "--auto"); err != nil {
		fmt.Fprintf(os.Stderr, "station storage: %v\n", err)
	} else {
		fmt.Printf("station storage: %s\n", strings.TrimSpace(out))
	}
}

func stationSnapshotStoreDir() string {
	return filepath.Join(stationStateBaseDir(), "snapshots")
}

func stationSnapshotDir(name string) string {
	return filepath.Join(stationSnapshotStoreDir(), name)
}

func stationSnapshotManifestPath(name string) string {
	return filepath.Join(stationSnapshotDir(name), "station-manifest.json")
}

func stationContainerConfigPath(id string) string {
	return filepath.Join(stationStateBaseDir(), "containers", id, "config.json")
}

func stationContainerLogPath(id string) string {
	return filepath.Join(stationStateBaseDir(), "containers", id, "output.log")
}

func stationProxyConfigPath(app string) string {
	return filepath.Join(stationStateBaseDir(), "proxies", app, "proxy.json")
}

func stationProxyLogPath(app string) string {
	return filepath.Join(stationStateBaseDir(), "proxies", app, "proxy.log")
}

func newStationRuntime(dataDir string) *StationRuntime {
	migrateStationHostState()
	// Releases without a daemon kept volumes here. Never replace them silently.
	if entries, _ := os.ReadDir(filepath.Join(dataDir, "station-volumes")); dataDir != "" && len(entries) > 0 {
		fmt.Fprintf(os.Stderr, "warning: %s holds volumes of an older Station release; the daemon does not use them, copy what you need\n", filepath.Join(dataDir, "station-volumes"))
	}
	// Start the station daemon in the background so it is warm before the first
	// deploy.  The daemon process itself keeps the WSL2 VM alive — no separate
	// keep-alive ping loop is needed.
	if runtime.GOOS == "windows" {
		startStationAgentBackground()
	}
	return &StationRuntime{}
}

func stationAppName(app string, env DeployEnv, branch string) string {
	return fmt.Sprintf("relay__%s__%s__%s__app", safe(app), safe(string(env)), safe(branch))
}

func stationProxyName(app string, env DeployEnv, branch string) string {
	return fmt.Sprintf("relay__%s__%s__%s__proxy", safe(app), safe(string(env)), safe(branch))
}

func stationSnapshotName(app string, env DeployEnv, branch, deployID string) string {
	return fmt.Sprintf("relay__%s__%s__%s__%s", safe(app), safe(string(env)), safe(branch), safe(deployID))
}

func stationSnapshotPrefix(app string, env DeployEnv, branch string) string {
	return fmt.Sprintf("relay__%s__%s__%s__", safe(app), safe(string(env)), safe(branch))
}

func stationSourceDirCandidates() []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, 6)
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return
		}
		if _, ok := seen[abs]; ok {
			return
		}
		seen[abs] = struct{}{}
		out = append(out, abs)
	}

	add(os.Getenv("RELAY_STATION_SOURCE_DIR"))
	add(os.Getenv("RELAY_VESSEL_SOURCE_DIR"))
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		add(filepath.Join(exeDir, "..", "station"))
		add(filepath.Join(exeDir, "station"))
		add(filepath.Join(exeDir, "..", "vessel"))
		add(filepath.Join(exeDir, "vessel"))
	}
	if wd, err := os.Getwd(); err == nil {
		add(filepath.Join(wd, "..", "station"))
		add(filepath.Join(wd, "station"))
		add(filepath.Join(wd, "..", "vessel"))
		add(filepath.Join(wd, "vessel"))
	}
	return out
}

func validstationSourceDir(dir string) bool {
	return fileExists(filepath.Join(dir, "go.mod")) && fileExists(filepath.Join(dir, "main.go"))
}

func findstationSourceDir() string {
	for _, dir := range stationSourceDirCandidates() {
		if validstationSourceDir(dir) {
			return dir
		}
	}
	return ""
}

func stationSourceNewerThanBinary(sourceDir, binaryPath string) bool {
	info, err := os.Stat(binaryPath)
	if err != nil {
		return true
	}
	binaryMod := info.ModTime()
	newer := false
	_ = filepath.Walk(sourceDir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil || info == nil || info.IsDir() {
			return nil
		}
		base := filepath.Base(path)
		if strings.HasSuffix(base, ".go") || base == "go.mod" || base == "go.sum" {
			if info.ModTime().After(binaryMod) {
				newer = true
			}
		}
		return nil
	})
	return newer
}

func ensurestationBinary() (string, error) {
	if override := strings.TrimSpace(os.Getenv("RELAY_STATION_BIN")); override != "" {
		if fileExists(override) {
			return filepath.Abs(override)
		}
		return "", fmt.Errorf("RELAY_STATION_BIN points to a missing file: %s", override)
	}
	if override := strings.TrimSpace(os.Getenv("RELAY_VESSEL_BIN")); override != "" {
		if fileExists(override) {
			return filepath.Abs(override)
		}
		return "", fmt.Errorf("RELAY_VESSEL_BIN points to a missing file: %s", override)
	}

	if sourceDir := findstationSourceDir(); sourceDir != "" {
		binaryPath := filepath.Join(sourceDir, stationBinaryName())
		legacyBinaryPath := binaryPath
		if len(stationBinaryCandidates()) > 1 {
			legacyBinaryPath = filepath.Join(sourceDir, stationBinaryCandidates()[1])
		}
		stationBuildMu.Lock()
		defer stationBuildMu.Unlock()
		if stationSourceNewerThanBinary(sourceDir, binaryPath) && stationSourceNewerThanBinary(sourceDir, legacyBinaryPath) {
			buildCtx, buildCancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer buildCancel()
			cmd := exec.CommandContext(buildCtx, "go", "build", "-o", binaryPath, ".")
			cmd.Dir = sourceDir
			setCmdHideWindow(cmd)
			out, err := cmd.CombinedOutput()
			if err != nil {
				return "", fmt.Errorf("build station from %s: %v (%s)", sourceDir, err, strings.TrimSpace(string(out)))
			}
		}
		if fileExists(binaryPath) {
			return binaryPath, nil
		}
		if legacyBinaryPath != binaryPath && fileExists(legacyBinaryPath) {
			return legacyBinaryPath, nil
		}
	}

	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		for _, name := range stationBinaryCandidates() {
			candidate := filepath.Join(exeDir, name)
			if fileExists(candidate) {
				return candidate, nil
			}
		}
	}

	return "", fmt.Errorf("station source/binary not found; keep station beside relayd or set RELAY_STATION_BIN (RELAY_VESSEL_BIN is also supported)")
}

// ensureVesselBinary remains for backward compatibility with existing call sites.
func ensureVesselBinary() (string, error) {
	return ensurestationBinary()
}

func loadStationManifest(snapshotName string) (*stationManifest, error) {
	data, err := os.ReadFile(stationSnapshotManifestPath(snapshotName))
	if err != nil {
		return nil, err
	}
	var manifest stationManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, err
	}
	if manifest.Env == nil {
		manifest.Env = map[string]string{}
	}
	return &manifest, nil
}

func stationCommand(manifest *stationManifest) ([]string, error) {
	if manifest == nil {
		return nil, fmt.Errorf("missing station manifest")
	}
	cmd := make([]string, 0, len(manifest.Entrypoint)+len(manifest.Cmd))
	cmd = append(cmd, manifest.Entrypoint...)
	cmd = append(cmd, manifest.Cmd...)
	if len(cmd) == 0 {
		return nil, fmt.Errorf("station snapshot has no entrypoint/cmd")
	}
	return cmd, nil
}

func mergestationEnv(manifestEnv, extraEnv map[string]string) []string {
	merged := map[string]string{}
	for key, value := range manifestEnv {
		merged[key] = value
	}
	for key, value := range extraEnv {
		merged[key] = value
	}
	keys := make([]string, 0, len(merged))
	for key := range merged {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	pairs := make([]string, 0, len(keys))
	for _, key := range keys {
		pairs = append(pairs, fmt.Sprintf("%s=%s", key, merged[key]))
	}
	return pairs
}

func stationContainerRunning(rec *stationContainerRecord) bool {
	if rec != nil && rec.DaemonManaged {
		return daemonContainerRunning(rec.ID, false, "")
	}
	return rec != nil && rec.PID > 0 && pidAlive(rec.PID)
}

func loadstationContainersByApp(appName string) ([]stationContainerRecord, error) {
	matches, err := filepath.Glob(filepath.Join(stationStateBaseDir(), "containers", "*", "config.json"))
	if err != nil {
		return nil, err
	}
	out := make([]stationContainerRecord, 0, len(matches))
	for _, match := range matches {
		data, readErr := os.ReadFile(match)
		if readErr != nil {
			continue
		}
		var rec stationContainerRecord
		if json.Unmarshal(data, &rec) != nil {
			continue
		}
		if rec.App != appName {
			continue
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Started.After(out[j].Started)
	})
	return out, nil
}

func latestStationContainerByApp(appName string) (*stationContainerRecord, error) {
	records, err := loadstationContainersByApp(appName)
	if err != nil || len(records) == 0 {
		return nil, err
	}
	for i := range records {
		if stationContainerRunning(&records[i]) {
			return &records[i], nil
		}
	}
	return &records[0], nil
}

func loadstationContainerByID(id string) (*stationContainerRecord, error) {
	data, err := os.ReadFile(stationContainerConfigPath(id))
	if err != nil {
		return nil, err
	}
	var rec stationContainerRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func loadstationProxyRecord(app string) *stationProxyRecord {
	if runtime.GOOS == "windows" && strings.HasPrefix(app, "relay__") {
		if port := daemonProxyPort(app); port > 0 {
			return &stationProxyRecord{App: app, ProxyPort: port, DaemonManaged: true}
		}
	}
	data, err := os.ReadFile(stationProxyConfigPath(app))
	if err != nil {
		return nil
	}
	var rec stationProxyRecord
	if json.Unmarshal(data, &rec) != nil {
		return nil
	}
	return &rec
}

type stationPortBinding struct {
	HostPort      int
	ContainerPort int
}

func parsestationPortBinding(binding string) stationPortBinding {
	binding = strings.TrimSpace(binding)
	if binding == "" {
		return stationPortBinding{}
	}
	parts := strings.Split(binding, ":")
	last := strings.TrimSpace(parts[len(parts)-1])
	containerPort, _ := strconv.Atoi(last)
	if len(parts) == 1 {
		return stationPortBinding{ContainerPort: containerPort}
	}
	hostPart := strings.TrimSpace(strings.Join(parts[:len(parts)-1], ":"))
	if hostPart == "" {
		return stationPortBinding{ContainerPort: containerPort}
	}
	hostPortText := hostPart
	if idx := strings.LastIndex(hostPart, ":"); idx >= 0 {
		hostPortText = strings.TrimSpace(hostPart[idx+1:])
	}
	hostPort, _ := strconv.Atoi(hostPortText)
	return stationPortBinding{
		HostPort:      hostPort,
		ContainerPort: containerPort,
	}
}

func stationPortFromEnv(envs []string) int {
	for _, pair := range envs {
		if !strings.HasPrefix(pair, "PORT=") {
			continue
		}
		port, _ := strconv.Atoi(strings.TrimPrefix(pair, "PORT="))
		if port > 0 {
			return port
		}
	}
	return 0
}

func stationSpecPort(spec ContainerSpec) int {
	for _, binding := range spec.PortBindings {
		if port := parsestationPortBinding(binding).ContainerPort; port > 0 {
			return port
		}
	}
	return stationPortFromEnv(spec.Env)
}

func stationFindFreePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port, nil
}

func stationEnvWithResolvedPort(envs []string, port int) []string {
	if port <= 0 {
		return append([]string{}, envs...)
	}
	out := make([]string, 0, len(envs)+1)
	replaced := false
	for _, pair := range envs {
		if strings.HasPrefix(pair, "PORT=") {
			if !replaced {
				out = append(out, fmt.Sprintf("PORT=%d", port))
				replaced = true
			}
			continue
		}
		out = append(out, pair)
	}
	if !replaced {
		out = append(out, fmt.Sprintf("PORT=%d", port))
	}
	return out
}

func stationResolvedRunPort(spec ContainerSpec) (int, []string, error) {
	envs := append([]string{}, spec.Env...)
	bridgeMode := spec.Network != "" && runtime.GOOS != "windows"
	for _, binding := range spec.PortBindings {
		parsed := parsestationPortBinding(binding)
		if parsed.ContainerPort <= 0 {
			continue
		}
		if bridgeMode {
			return parsed.ContainerPort, stationEnvWithResolvedPort(envs, parsed.ContainerPort), nil
		}
		hostPort := parsed.HostPort
		if hostPort <= 0 {
			var err error
			hostPort, err = stationFindFreePort()
			if err != nil {
				return 0, nil, err
			}
		}
		return hostPort, stationEnvWithResolvedPort(envs, hostPort), nil
	}
	return stationPortFromEnv(envs), envs, nil
}

func stationRuntimeLogPath(name string) string {
	if rec := loadstationProxyRecord(name); rec != nil {
		return stationProxyLogPath(name)
	}
	rec, err := latestStationContainerByApp(name)
	if err != nil || rec == nil {
		return ""
	}
	return stationContainerLogPath(rec.ID)
}

func stationSlotUpstream(runtime ContainerRuntime, name string, port int) string {
	if ip := strings.TrimSpace(runtime.ContainerIP(name)); ip != "" {
		return net.JoinHostPort(ip, strconv.Itoa(firstNonZero(port, 3000)))
	}
	hostPort := runtime.PublishedPort(name, port)
	if hostPort <= 0 {
		hostPort = firstNonZero(port, 3000)
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(hostPort))
}

func stripWSLNulls(b []byte) string {
	out := make([]byte, 0, len(b))
	for _, ch := range b {
		if ch != 0 && ch != '\r' {
			out = append(out, ch)
		}
	}
	return string(out)
}

func stationWSLDistro() string {
	if runtime.GOOS != "windows" {
		return ""
	}
	wslCtx, wslCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer wslCancel()
	wslListCmd := exec.CommandContext(wslCtx, "wsl.exe", "--list", "--quiet")
	setCmdHideWindow(wslListCmd)
	out, err := wslListCmd.CombinedOutput()
	if err != nil {
		return "station-linux"
	}
	var fallback string
	for _, line := range strings.Split(stripWSLNulls(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if fallback == "" {
			fallback = line
		}
		name := strings.ToLower(line)
		if name == "docker-desktop" || name == "docker-desktop-data" {
			continue
		}
		return line
	}
	if fallback != "" {
		return fallback
	}
	return "station-linux"
}

// vesselWSLDistro remains for backward compatibility with existing call sites.
func vesselWSLDistro() string {
	return stationWSLDistro()
}

// Use the candidate's actual endpoint. A log message or elapsed time
// cannot show whether a request reaches the application.
func stationEndpointReady(rec *stationContainerRecord, port int, path string) bool {
	if rec == nil {
		return false
	}
	if rec.DaemonManaged {
		return daemonContainerRunning(rec.ID, true, path)
	}
	if !stationContainerRunning(rec) {
		return false
	}
	if ip := strings.TrimSpace(rec.IP); ip != "" {
		return runtimeHTTPReadyOnPath(net.JoinHostPort(ip, strconv.Itoa(port)), path)
	}
	return rec.Port > 0 && runtimeHTTPReadyOnPath(net.JoinHostPort("127.0.0.1", strconv.Itoa(rec.Port)), path)
}

// stationWaitReadyViaDaemon delegates the readiness wait to the Station
// daemon, which probes next to the container every 0.25–20 ms and returns the
// moment it answers or exits. It reports done=false when no capable daemon is
// available, and the caller falls back to polling.
func stationWaitReadyViaDaemon(log func(string, ...any), name string, port int, timeout time.Duration, readinessPath string) (bool, error) {
	agent, err := getStationAgent()
	if err != nil || agent == nil || timeout <= 0 {
		return false, nil
	}
	rec, err := latestStationContainerByApp(name)
	if err != nil || rec == nil || rec.ID == "" {
		return false, nil
	}
	path := strings.TrimSpace(readinessPath)
	strict := path != ""
	if path == "" {
		path = "/"
	}
	res, err := agent.WaitReady(rec.ID, path, strict, timeout)
	if err != nil {
		return false, nil
	}
	if res.Ready {
		if log != nil {
			log("%s ready after %.1f ms (%d probes, HTTP %d)", name, res.ElapsedUS/1000, res.Probes, res.Status)
		}
		return true, nil
	}
	if res.LogTail != "" && log != nil {
		for _, line := range strings.Split(res.LogTail, "\n") {
			log("  %s", line)
		}
	}
	if strings.Contains(res.Error, "exited") || strings.Contains(res.Error, "not running") {
		code := ""
		if res.ExitCode != nil {
			code = fmt.Sprintf(" (exit code %d)", *res.ExitCode)
		}
		return true, fmt.Errorf("container %s exited before becoming ready on port %d%s", name, firstNonZero(port, 3000), code)
	}
	return true, fmt.Errorf("%s did not become ready on port %d: %s", name, firstNonZero(port, 3000), res.Error)
}

func stationProbeDelay(attempt int) time.Duration {
	return min(500*time.Millisecond, 20*time.Millisecond<<min(attempt, 5))
}

func waitForPort(log func(string, ...any), port int, timeout time.Duration, label string) error {
	deadline := time.Now().Add(timeout)
	for attempts := 0; time.Now().Before(deadline); attempts++ {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 2*time.Second)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		if log != nil && attempts > 0 && attempts%10 == 0 {
			log("waiting for %s on port %d", label, port)
		}
		time.Sleep(stationProbeDelay(attempts))
	}
	return fmt.Errorf("%s did not become ready on port %d within %s", label, port, timeout)
}

func stationExec(bin string, args ...string) (string, error) {
	cmd := exec.Command(bin, args...)
	setCmdHideWindow(cmd)
	out, err := runCommandCaptured(cmd)
	if err != nil {
		return string(out), fmt.Errorf("%v (%s)", err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func (r *StationRuntime) binary() (string, error) {
	return ensurestationBinary()
}

func (r *StationRuntime) command(bin string, args ...string) *exec.Cmd {
	cmd := exec.Command(bin, args...)
	setCmdHideWindow(cmd)
	return cmd
}

func (r *StationRuntime) commandCtx(ctx context.Context, bin string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, args...)
	setCmdHideWindow(cmd)
	return cmd
}

func (r *StationRuntime) run(args ...string) ([]byte, error) {
	bin, err := r.binary()
	if err != nil {
		return nil, err
	}
	cmd := r.command(bin, args...)
	return runCommandCaptured(cmd)
}

func (r *StationRuntime) runWithTimeout(timeout time.Duration, args ...string) ([]byte, error) {
	bin, err := r.binary()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	setCmdHideWindow(cmd)
	return runCommandCaptured(cmd)
}

// runDetachedViaAgent tries to start the container through the WSL2 daemon.
// Returns (true, nil) on success, (true, err) on a hard error that should be
// returned immediately, or (false, nil) when the agent is unavailable and the
// caller should fall through to the legacy wsl.exe path.
func runDetachedViaAgent(spec ContainerSpec) (bool, error) {
	agent, err := getStationAgent()
	if err != nil || agent == nil {
		return false, nil
	}
	netMode, network, publish := stationAgentNetMode(spec)
	port, envs, portErr := stationResolvedRunPort(spec)
	if publish {
		port = stationSpecPort(spec)
		envs = stationEnvWithResolvedPort(spec.Env, port)
	}
	if portErr != nil {
		return true, fmt.Errorf("resolve station port for %s: %w", spec.Name, portErr)
	}
	req := agentRunContainerReq{
		App:         spec.Name,
		Image:       spec.Image,
		Command:     spec.Command,
		Env:         envs,
		Volumes:     spec.Volumes,
		ExtraHosts:  spec.ExtraHosts,
		NetMode:     netMode,
		Network:     network,
		Restart:     spec.RestartPolicy,
		Port:        port,
		CPUs:        strings.TrimSpace(spec.CPULimit),
		Memory:      strings.TrimSpace(spec.MemLimit),
		PidsLimit:   spec.PIDsLimit,
		User:        strings.TrimSpace(spec.User),
		ReadOnly:    spec.ReadOnlyRootFS,
		Tmpfs:       spec.Tmpfs,
		CapDrop:     spec.DropCapabilities,
		Publish:     publish,
		StopGraceMS: int(spec.StopGrace.Milliseconds()),
	}
	resp, runErr := agent.RunContainer(req)
	if runErr == nil && publish && resp != nil && resp.HostPort == 0 {
		agent.StopApp(spec.Name)
		return true, fmt.Errorf("Station daemon lacks isolated port publishing, upgrade required")
	}
	if runErr != nil {
		resetStationAgent()
		return true, runErr
	}
	// On Linux the daemon's own record is visible on this filesystem. On
	// Windows, save a minimal record so IsRunning / PublishedPort / readiness
	// can find the daemon-managed container; the daemon owns the PID.
	if resp != nil && runtime.GOOS == "windows" {
		// A published bridge container looks like a host-network one from
		// Windows: reachable on 127.0.0.1:HostPort.
		recPort, recIP, recNet := firstNonZero(resp.Port, port), resp.IP, netMode
		if resp.HostPort > 0 {
			recPort, recIP, recNet = resp.HostPort, "", "host"
		}
		rec := stationContainerRecord{
			DaemonManaged: true,
			ID:            resp.ID,
			App:           spec.Name,
			PID:           resp.PID,
			Port:          recPort,
			NetMode:       recNet,
			IP:            recIP,
			Image:         spec.Image,
			Started:       time.Now(),
		}
		recPath := stationContainerConfigPath(rec.ID)
		if mkErr := os.MkdirAll(filepath.Dir(recPath), 0755); mkErr == nil {
			if data, marshalErr := json.Marshal(rec); marshalErr == nil {
				_ = os.WriteFile(recPath, data, 0644)
			}
		}
	}
	return true, nil
}

// stationAgentNetMode picks the network for a daemon-run container. Every
// container gets its own network namespace on a bridge for its Relay network
// (one per app lane, isolated from other lanes). On Windows, a container
// with published ports is also given one of the daemon's pre-forwarded
// loopback ports, so Windows reaches it without waiting for WSL to notice a
// new listener.
func stationAgentNetMode(spec ContainerSpec) (netMode, network string, publish bool) {
	publish = runtime.GOOS == "windows" && len(spec.PortBindings) > 0
	return "bridge", spec.Network, publish
}

func (r *StationRuntime) RunDetached(spec ContainerSpec) error {
	// Both native Linux and WSL use the daemon to enforce isolation and limits.
	if ok, err := runDetachedViaAgent(spec); ok {
		return err
	}

	return fmt.Errorf("Station daemon unavailable, cannot enforce lane isolation and limits")
}

func (r *StationRuntime) Remove(name string) { _ = r.stop(name) }

// stop removes an app's containers and proxy, and reports when one is still
// running because the daemon could not be reached.
func (r *StationRuntime) stop(name string) error {
	r.stopOnce(name)
	if !r.IsRunning(name) {
		return nil
	}
	resetStationAgent() // the cached connection may belong to an old daemon
	r.stopOnce(name)
	if r.IsRunning(name) {
		return fmt.Errorf("Station could not stop %s; it is still running", name)
	}
	return nil
}

func (r *StationRuntime) stopOnce(name string) {
	// Agent fast path: single HTTP call instead of multiple wsl.exe spawns.
	if agent, err := getStationAgent(); err == nil && agent != nil {
		records, _ := loadstationContainersByApp(name)
		if agent.StopApp(name) {
			for _, rec := range records {
				// The daemon owns the filesystem. Delete only this host's status stub.
				if rec.DaemonManaged && len(rec.ID) == 8 && strings.Trim(rec.ID, "0123456789abcdef") == "" {
					_ = os.Remove(stationContainerConfigPath(rec.ID))
					_ = os.Remove(filepath.Dir(stationContainerConfigPath(rec.ID)))
				}
			}
		}
		return
	}
	// Legacy path.
	if bin, err := r.binary(); err == nil {
		_, _ = stationExec(bin, "proxy", "stop", name)
		records, _ := loadstationContainersByApp(name)
		for _, rec := range records {
			_, _ = stationExec(bin, "stop", rec.ID)
		}
	}
}

func (r *StationRuntime) ContainerExists(name string) bool {
	if strings.TrimSpace(name) == "" {
		return false
	}
	if _, err := loadstationContainerByID(name); err == nil {
		return true
	}
	if rec, err := latestStationContainerByApp(name); err == nil && rec != nil {
		return true
	}
	return loadstationProxyRecord(name) != nil
}

func (r *StationRuntime) IsRunning(name string) bool {
	if rec, err := latestStationContainerByApp(name); err == nil && stationContainerRunning(rec) {
		return true
	}
	if proxy := loadstationProxyRecord(name); proxy != nil && (proxy.DaemonManaged || proxy.PID > 0 && pidAlive(proxy.PID)) {
		return true
	}
	return false
}

func (r *StationRuntime) ContainerIP(name string) string {
	rec, err := latestStationContainerByApp(name)
	if err != nil || rec == nil {
		return ""
	}
	return strings.TrimSpace(rec.IP)
}

func (r *StationRuntime) PublishedPort(name string, containerPort int) int {
	if proxy := loadstationProxyRecord(name); proxy != nil {
		return proxy.ProxyPort
	}
	rec, err := latestStationContainerByApp(name)
	if err != nil || rec == nil {
		return 0
	}
	if strings.TrimSpace(rec.IP) != "" && strings.EqualFold(strings.TrimSpace(rec.NetMode), "bridge") {
		return 0
	}
	return rec.Port
}

func (r *StationRuntime) Exec(container string, cmd []string) ([]byte, error) {
	if len(cmd) == 0 {
		return nil, fmt.Errorf("station exec requires a command")
	}
	target := strings.TrimSpace(container)
	if target == "" {
		return nil, fmt.Errorf("station exec requires a container name")
	}
	if rec, err := loadstationContainerByID(target); err == nil && stationContainerRunning(rec) {
		target = rec.ID
	} else if rec, err := latestStationContainerByApp(target); err == nil && rec != nil && stationContainerRunning(rec) {
		target = rec.ID
	} else if proxy := loadstationProxyRecord(target); proxy != nil && (proxy.DaemonManaged || proxy.PID > 0 && pidAlive(proxy.PID)) {
		return nil, fmt.Errorf("station exec does not support proxy process %s", container)
	} else {
		return nil, fmt.Errorf("no running station container for %s", container)
	}
	args := append([]string{"exec", target}, cmd...)
	return r.run(args...)
}

func (r *StationRuntime) NetworkConnect(container, network string) error {
	return nil
}

func (r *StationRuntime) EnsureNetwork(name string) error {
	return nil
}

func (r *StationRuntime) RemoveNetwork(name string) {}

func (r *StationRuntime) RemoveVolume(name string) {
	if err := r.removeVolume(name); err != nil {
		fmt.Fprintf(os.Stderr, "station: %v\n", err)
	}
}

// removeVolume deletes a named volume through the daemon, which owns it.
func (r *StationRuntime) removeVolume(name string) error {
	if strings.TrimSpace(name) == "" {
		return nil
	}
	a, err := getStationAgent()
	if err != nil || a == nil {
		if len(stationVolumesOnHost(name)) == 0 {
			return nil // no Station here
		}
		return fmt.Errorf("volume %s was kept: Station daemon unavailable", name)
	}
	_, err = a.volume(http.MethodDelete, name)
	return err
}

func stationVolumesOnHost(name string) []os.DirEntry {
	entries, _ := os.ReadDir(filepath.Join(stationStateBaseDir(), "volumes", name))
	return entries
}

func (r *StationRuntime) Build(ctx context.Context, tag, contextDir, dockerfilePath string, buildArgs map[string]string, _ map[string]string, logw io.Writer, _ string) error {
	bin, err := r.binary()
	if err != nil {
		return err
	}
	df := dockerfilePath
	if strings.TrimSpace(df) == "" {
		df = filepath.Join(contextDir, "Dockerfile")
	}
	buildDir := filepath.Join(stationStateBaseDir(), "runtime-builds", safe(tag))
	_ = os.RemoveAll(buildDir)
	if err := os.MkdirAll(buildDir, 0755); err != nil {
		return err
	}
	defer os.RemoveAll(buildDir)
	buildCmd := r.commandCtx(ctx, bin, "build-dockerfile", df, contextDir, buildDir)
	buildCmd.Dir = contextDir
	configureStationBuild(buildCmd)
	buildCmd.Stdout = logw
	buildCmd.Stderr = logw
	if err := buildCmd.Run(); err != nil {
		return err
	}
	saveCmd := r.commandCtx(ctx, bin, "snapshot", "save", tag, buildDir)
	saveCmd.Dir = contextDir
	saveCmd.Stdout = logw
	saveCmd.Stderr = logw
	return saveCmd.Run()
}

func (r *StationRuntime) Pull(image string) error {
	if strings.TrimSpace(image) == "" {
		return nil
	}
	_, err := r.run("image", "pull", image)
	return err
}

func (r *StationRuntime) RemoveImage(ref string) {
	if strings.TrimSpace(ref) == "" || ref == "." || ref == ".." || filepath.Base(ref) != ref || strings.ContainsAny(ref, "/:\\") {
		return
	}
	_ = os.RemoveAll(stationSnapshotDir(ref))
}

func (r *StationRuntime) ListImages(repo string) ([]string, error) {
	entries, err := os.ReadDir(stationSnapshotStoreDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			out = append(out, entry.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}

func tailLines(text string, tail int) []string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if tail > 0 && len(lines) > tail {
		lines = lines[len(lines)-tail:]
	}
	return lines
}

func followFileStream(ctx context.Context, path string, tail int) (io.ReadCloser, error) {
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		var data []byte
		var err error
		for start := time.Now(); ; {
			data, err = os.ReadFile(path)
			if err == nil {
				break
			}
			if time.Since(start) > 10*time.Second {
				_ = pw.CloseWithError(fmt.Errorf("log not found"))
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
		}

		for _, line := range tailLines(string(data), tail) {
			if strings.TrimSpace(line) == "" {
				continue
			}
			_, _ = fmt.Fprintln(pw, line)
		}

		f, err := os.Open(path)
		if err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		defer f.Close()
		if _, err := f.Seek(int64(len(data)), io.SeekStart); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		reader := bufio.NewReaderSize(f, 64*1024)
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			line, readErr := reader.ReadString('\n')
			if len(line) > 0 {
				trimmed := strings.TrimRight(line, "\r\n")
				if trimmed != "" {
					_, _ = fmt.Fprintln(pw, trimmed)
				}
			}
			if readErr == io.EOF {
				time.Sleep(250 * time.Millisecond)
				continue
			}
			if readErr != nil {
				_ = pw.CloseWithError(readErr)
				return
			}
		}
	}()
	return pr, nil
}

func (r *StationRuntime) LogStream(ctx context.Context, name string, tail int, since string) (io.ReadCloser, error) {
	deadline := time.Now().Add(10 * time.Second)
	for {
		path := stationRuntimeLogPath(name)
		if path != "" {
			return followFileStream(ctx, path, tail)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("log not found")
		}
		if ctx != nil {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
			continue
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (s *Server) buildStationSnapshot(ctx context.Context, repoDir, dockerfilePath, snapshotName string, logw io.Writer) (*stationManifest, error) {
	if snapshotName == "" || snapshotName == "." || snapshotName == ".." || filepath.Base(snapshotName) != snapshotName {
		return nil, fmt.Errorf("invalid snapshot name")
	}
	if runtime.GOOS == "linux" {
		if _, err := os.Lstat(stationSnapshotDir(snapshotName)); err == nil {
			return nil, fmt.Errorf("immutable Station snapshot %q already exists, use a new deployment ID", snapshotName)
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}
	// ── Fast path: delegate entirely to the long-lived WSL2 daemon ───────────
	// The daemon builds and saves the snapshot in WSL2-native ext4 storage in
	// one round-trip, returning the manifest over HTTP.  No Windows-side rootfs
	// copy, no manifest stub, no separate wsl.exe snapshot-save call.
	if runtime.GOOS == "windows" {
		if agent, err := getStationAgent(); err == nil && agent != nil {
			fmt.Fprintf(logw, "[build] delegating to station daemon (WSL2)\n")
			m, agentErr := agent.BuildDockerfile(ctx, dockerfilePath, repoDir, snapshotName, logw)
			if agentErr == nil {
				return m, nil
			}
			fmt.Fprintf(logw, "[station] warn: daemon build failed (%v); falling back to wsl.exe path\n", agentErr)
			resetStationAgent()
		}
	}

	// ── Legacy path (non-Windows or daemon unavailable) ───────────────────────
	bin, err := ensurestationBinary()
	if err != nil {
		return nil, err
	}
	vr, ok := s.runtimeForEngine(EngineStation).(*StationRuntime)
	if !ok || vr == nil {
		vr = newStationRuntime(s.dataDir)
	}

	// Use the station tmpfs base dir (same filesystem as the OCI cache, overlays,
	// and snapshot store) so materializeStageRootfs and snapshot save can use
	// hardlinks instead of byte-for-byte file copies across filesystems.
	buildDir := filepath.Join(stationStateBaseDir(), "station-builds", snapshotName)
	_ = os.RemoveAll(buildDir)
	if err := os.MkdirAll(buildDir, 0755); err != nil {
		return nil, fmt.Errorf("create station build dir: %w", err)
	}
	defer os.RemoveAll(buildDir)

	fmt.Fprintf(logw, "[build] running station build-dockerfile\n")
	if err := runLoggedCommandWithContext(
		ctx,
		repoDir,
		logw,
		stationBuildStepTimeout(),
		"station build-dockerfile",
		bin,
		"build-dockerfile", dockerfilePath, repoDir, buildDir,
	); err != nil {
		return nil, fmt.Errorf("station build-dockerfile failed: %w", err)
	}
	fmt.Fprintf(logw, "[build] station build-dockerfile done\n")

	// Deployment IDs give each build a fresh snapshot name. On Linux,
	// publishing the complete directory avoids a second process and tree walk.
	if runtime.GOOS == "linux" {
		if _, err := os.Stat(filepath.Join(buildDir, "station-manifest.json")); err != nil {
			return nil, err
		}
		if err := os.MkdirAll(stationSnapshotStoreDir(), 0755); err != nil {
			return nil, err
		}
		if err := os.Rename(buildDir, stationSnapshotDir(snapshotName)); err != nil {
			return nil, fmt.Errorf("publish Station snapshot: %w", err)
		}
		return loadStationManifest(snapshotName)
	}
	// Windows WSL2 fast-save: if the build wrote output to a WSL2-internal
	// directory, save the snapshot there via hardlinks (ext4 → ext4, instant).
	if runtime.GOOS == "windows" {
		if wslBuildDir, err := wslBuildDirFromBreadcrumb(buildDir); err == nil {
			if distro := stationWSLDistro(); distro != "" {
				if snapErr := wslSaveSnapshot(distro, snapshotName, wslBuildDir, logw); snapErr == nil {
					if serr := wslWriteWindowsManifestStub(snapshotName, buildDir); serr != nil {
						fmt.Fprintf(logw, "[station] warn: manifest stub: %v\n", serr)
					}
					cleanCmd := exec.Command("wsl.exe", "-d", distro, "-u", "root", "-e", "sh", "-c",
						"rm -rf "+shqSimple(wslBuildDir))
					setCmdHideWindow(cleanCmd)
					_ = cleanCmd.Run()
					return loadStationManifest(snapshotName)
				}
				fmt.Fprintf(logw, "[station] warn: WSL2 fast snapshot save failed; falling back to Windows save\n")
			}
		}
	}

	// Standard path: save snapshot on Windows, then sync to WSL2.
	_ = os.RemoveAll(stationSnapshotDir(snapshotName))
	fmt.Fprintf(logw, "[build] running station snapshot save\n")
	if err := runLoggedCommandWithContext(
		ctx,
		repoDir,
		logw,
		stationBuildStepTimeout(),
		"station snapshot save",
		bin,
		"snapshot", "save", snapshotName, buildDir,
	); err != nil {
		return nil, fmt.Errorf("station snapshot save failed: %w", err)
	}
	fmt.Fprintf(logw, "[build] station snapshot save done\n")
	if runtime.GOOS == "windows" {
		if distro := stationWSLDistro(); distro != "" {
			syncSnapshotToWSL2(distro, snapshotName, logw)
		}
	}

	return loadStationManifest(snapshotName)
}

func (s *Server) stopStationLane(app string, env DeployEnv, branch string) error {
	if s.stationRuntime == nil {
		return fmt.Errorf("Station runtime unavailable")
	}
	var errs []error
	stop := func(name string) { errs = append(errs, s.stopStationContainer(name)) }
	for _, slot := range []string{"blue", "green"} {
		for _, name := range s.slotReplicaNames(app, env, branch, slot) {
			stop(name)
		}
	}
	for _, name := range []string{
		appBaseContainerName(app, env, branch),
		stationAppName(app, env, branch),
		stationProxyName(app, env, branch),
	} {
		stop(name)
	}
	return errors.Join(errs...)
}

// stationProxyParams bundles the arguments shared by all proxy-related helpers,
// keeping individual function signatures under the 7-parameter limit.
type stationProxyParams struct {
	activePool, standbyPool []string
	standbyUpstream         string
	transport               string
	app                     string
	env                     DeployEnv
	branch                  string
	activeSlot              string
	standbySlot             string
	servicePort             int
	hostPort                int
	mode                    string
	trafficMode             string
	publicHost              string
	authURL                 string
	sessionURL              string
	sessionToken            string
	policy                  edgePolicy
	recreate                bool
}

func (s *Server) ensurestationEdgeProxyViaAgent(log func(string, ...any), vrt ContainerRuntime, p stationProxyParams) error {
	agent, agentErr := getStationAgent()
	if agentErr != nil || agent == nil {
		return fmt.Errorf("Station daemon unavailable")
	}
	if p.mode == "tcp" {
		p.transport = "tcp"
		p.authURL, p.policy = "", edgePolicy{}
	}
	p.activePool = s.stationPool(vrt, p, p.activeSlot)
	p.standbyPool = s.stationPool(vrt, p, p.standbySlot)
	if (p.transport != "" || len(p.activePool) > 0 || len(p.standbyPool) > 0) && !agent.routePoolsSupported() {
		return fmt.Errorf("Station daemon upgrade required for TCP and replica routing")
	}
	proxyName := appBaseContainerName(p.app, p.env, p.branch)
	targetPort := firstNonZero(p.hostPort, defaultHostPort(p.env))
	activeUpstream := stationSlotUpstream(vrt, appSlotContainerName(p.app, p.env, p.branch, p.activeSlot), s.slotPort(p.app, p.env, p.branch, p.activeSlot, p.servicePort))
	if p.standbySlot != "" {
		p.standbyUpstream = stationSlotUpstream(vrt, appSlotContainerName(p.app, p.env, p.branch, p.standbySlot), s.slotPort(p.app, p.env, p.branch, p.standbySlot, p.servicePort))
	}

	var proxyOpErr error
	if p.recreate || !vrt.IsRunning(proxyName) {
		proxyOpErr = agentProxyStart(agent, vrt, proxyName, activeUpstream, targetPort, p)
	} else {
		proxyOpErr = agentProxySwap(agent, vrt, proxyName, activeUpstream, p)
		if errors.Is(proxyOpErr, errAgentLegacyProxy) {
			// Started by an older Station release, which cannot confirm switches.
			if log != nil {
				log("replacing the edge proxy started by an older Station release")
			}
			proxyOpErr = agentProxyStart(agent, vrt, proxyName, activeUpstream, targetPort, p)
		}
	}
	if proxyOpErr != nil {
		resetStationAgent()
		return proxyOpErr
	}
	if p.recreate {
		return waitForPort(log, targetPort, 10*time.Second, proxyName)
	}
	return nil
}

func agentProxyStart(agent *stationAgent, vrt ContainerRuntime, proxyName, activeUpstream string, targetPort int, p stationProxyParams) error {
	if vrt.IsRunning(proxyName) && vrt.PublishedPort(proxyName, 3000) != targetPort && !hostPortAvailable(targetPort) {
		return fmt.Errorf("host port %d is already in use; the lane keeps its current route", targetPort)
	}
	vrt.Remove(proxyName)
	req := agentProxyReq{Transport: p.transport, ActiveUpstreams: p.activePool, StandbyUpstreams: p.standbyPool,
		App:            proxyName,
		Port:           targetPort,
		ActiveUpstream: activeUpstream,
		ActiveSlot:     p.activeSlot,
		TrafficMode:    firstNonEmpty(normalizeTrafficMode(p.trafficMode), "edge"),
		CookieName:     edgeCookieName(p.app, p.env, p.branch),
		AuthURL:        strings.TrimSpace(p.authURL),
		SessionURL:     p.sessionURL,
		SessionToken:   p.sessionToken,
		AccessPolicy:   p.policy.Access,
		IPAllowlist:    p.policy.Allowlist,
		TrustForwarded: p.policy.TrustForwarded,
	}
	if p.standbySlot != "" {
		req.StandbyUpstream = p.standbyUpstream
		req.StandbySlot = p.standbySlot
	}
	if strings.ToLower(strings.TrimSpace(p.mode)) == "traefik" && strings.TrimSpace(p.publicHost) != "" {
		req.PublicHost = strings.TrimSpace(p.publicHost)
	}
	_, err := agent.ProxyStart(req)
	return err
}

func agentProxySwap(agent *stationAgent, vrt ContainerRuntime, proxyName, activeUpstream string, p stationProxyParams) error {
	req := agentProxyReq{Transport: p.transport, ActiveUpstreams: p.activePool, StandbyUpstreams: p.standbyPool,
		App:            proxyName,
		ActiveUpstream: activeUpstream,
		ActiveSlot:     p.activeSlot,
		TrafficMode:    firstNonEmpty(normalizeTrafficMode(p.trafficMode), "edge"),
		CookieName:     edgeCookieName(p.app, p.env, p.branch),
		AuthURL:        strings.TrimSpace(p.authURL),
		SessionURL:     p.sessionURL,
		SessionToken:   p.sessionToken,
		AccessPolicy:   p.policy.Access,
		IPAllowlist:    p.policy.Allowlist,
		TrustForwarded: p.policy.TrustForwarded,
	}
	if p.standbySlot != "" {
		req.StandbyUpstream = p.standbyUpstream
		req.StandbySlot = p.standbySlot
	} else {
		req.ClearStandby = true
	}
	if strings.ToLower(strings.TrimSpace(p.mode)) == "traefik" && strings.TrimSpace(p.publicHost) != "" {
		req.PublicHost = strings.TrimSpace(p.publicHost)
	} else if !p.recreate {
		req.ClearPublicHost = true
	}
	return agent.ProxySwap(req)
}

func (s *Server) ensurestationEdgeProxy(log func(string, ...any), app string, env DeployEnv, branch string, activeSlot string, standbySlot string, servicePort int, hostPort int, mode string, trafficMode string, publicHost string, recreate bool) error {
	runtime := s.runtimeForEngine(EngineStation)
	sessionURL, sessionToken := "", ""
	if normalizeTrafficMode(trafficMode) == "session" {
		var err error
		sessionToken, err = s.edgeSessionToken(app, env, branch)
		if err != nil {
			return err
		}
		// Unlike nginx, the Station proxy adds no lane headers.
		sessionURL = edgeSessionProxyURL(listenAddrPort(s.httpAddr), "127.0.0.1", app, env, branch) + "?" +
			url.Values{"app": {app}, "env": {string(env)}, "branch": {branch}}.Encode()
	}
	activeSlot = normalizeActiveSlot(activeSlot)
	standbySlot = normalizeActiveSlot(standbySlot)
	if standbySlot != "" && !runtime.IsRunning(appSlotContainerName(app, env, branch, standbySlot)) {
		standbySlot = ""
		if st, err := s.getAppState(app, env, branch); err == nil && st != nil && normalizeActiveSlot(st.ActiveSlot) == activeSlot {
			st.StandbySlot = ""
			st.DrainUntil = 0
			_ = s.saveAppState(st)
			s.broadcastSnapshot()
		}
	}

	// ── Agent fast path ───────────────────────────────────────────────────────
	return s.ensurestationEdgeProxyViaAgent(log, runtime, stationProxyParams{
		app: app, env: env, branch: branch,
		activeSlot: activeSlot, standbySlot: standbySlot,
		servicePort: servicePort, hostPort: hostPort,
		mode: mode, trafficMode: trafficMode, publicHost: publicHost,
		authURL:    edgeAuthProxyURL(listenAddrPort(s.httpAddr), app, env, branch, "127.0.0.1"),
		sessionURL: sessionURL, sessionToken: sessionToken,
		policy:   s.laneEdgePolicy(app, env, branch, mode),
		recreate: recreate,
	})
}

func (s *Server) cleanupstationStandbySlotAfter(app string, env DeployEnv, branch string, activeSlot string, oldSlot string, servicePort int, hostPort int, mode string, trafficMode string, publicHost string, wait time.Duration) {
	runtime := s.runtimeForEngine(EngineStation)
	cleanup := func() {
		lock := s.edgeProxyLock(app, env, branch)
		lock.Lock()
		defer lock.Unlock()
		st, err := s.getAppState(app, env, branch)
		if err != nil || st == nil || normalizeActiveSlot(st.ActiveSlot) != normalizeActiveSlot(activeSlot) || normalizeActiveSlot(st.StandbySlot) != normalizeActiveSlot(oldSlot) || st.Stopped || firstNonEmptyEngine(st.Engine) != EngineStation {
			return // A later deployment owns this slot; this timer is stale.
		}
		if err := s.ensurestationEdgeProxy(nil, app, env, branch, activeSlot, "", servicePort, hostPort, mode, trafficMode, publicHost, false); err != nil {
			s.auditLog("relay-rollout", "rollout.retire_retry", app, fmt.Sprintf("env=%s branch=%s err=%v", env, branch, err))
			s.cleanupstationStandbySlotAfter(app, env, branch, activeSlot, oldSlot, servicePort, hostPort, mode, trafficMode, publicHost, 10*time.Second)
			return
		}
		// The Station proxy reloads its slot record asynchronously.
		time.Sleep(time.Second)
		s.removeSlotContainers(runtime, app, env, branch, oldSlot)
		if runtime.IsRunning(appSlotContainerName(app, env, branch, oldSlot)) {
			s.cleanupstationStandbySlotAfter(app, env, branch, activeSlot, oldSlot, servicePort, hostPort, mode, trafficMode, publicHost, 10*time.Second)
			return
		}
		st.StandbySlot = ""
		st.DrainUntil = 0
		if err := s.saveAppState(st); err == nil {
			s.broadcastSnapshot()
		}
	}
	if wait <= 0 {
		cleanup()
		return
	}
	go func() {
		time.Sleep(wait)
		cleanup()
	}()
}

func (s *Server) runStationApp(log func(string, ...any), req DeployRequest, snapshotName string, extraEnv map[string]string) error {
	runtime := s.stationRuntime
	if runtime == nil {
		return fmt.Errorf("Station runtime unavailable")
	}
	services := req.stationServices
	if services == nil {
		var resolveErr error
		services, resolveErr = s.resolveCompanionSpecs(req.App, req.Env, req.Branch, s.workspaceRepoDir(req.App, req.Env, req.Branch))
		if resolveErr != nil {
			return resolveErr
		}
	}
	s.warnDockerDataNotCopied(log, req.App, req.Env, req.Branch, services)
	companions, err := s.stationCompanions(req.App, req.Env, req.Branch, services, false)
	if err != nil {
		return err
	}
	// Existing lane secrets take precedence over generated connection URLs.
	for k, v := range extraEnv {
		companions.Environment[k] = v
	}
	extraEnv = companions.Environment
	servicePort := firstNonZero(req.ServicePort, 3000)
	hostPort := firstNonZero(req.HostPort, defaultHostPort(req.Env))
	mode := firstNonEmpty(strings.ToLower(strings.TrimSpace(req.Mode)), "port")
	trafficMode := firstNonEmpty(normalizeTrafficMode(req.TrafficMode), "edge")
	if req.ReadinessPath == "" && !directMode(mode) {
		req.ReadinessPath = s.imageReadinessPath(req.App, req.Env, req.Branch, snapshotName)
	}
	networkName := appNetworkName(req.App, req.Env, req.Branch)
	if err := runtime.EnsureNetwork(networkName); err != nil {
		return fmt.Errorf("ensure station network: %w", err)
	}

	state, stateErr := s.getAppState(req.App, req.Env, req.Branch)
	if stateErr != nil && stateErr != sql.ErrNoRows {
		return fmt.Errorf("load Station lane: %w", stateErr)
	}
	if len(req.stationVolumes) == 0 && state != nil {
		req.stationVolumes = state.Volumes
	}
	mounts, err := stationLaneVolumes(req.App, req.Env, req.Branch, req.stationVolumes)
	if err != nil {
		return err
	}
	req.stationVolumes = mounts
	if directMode(mode) {
		if err := validateDirect(req, EngineStation, state); err != nil {
			return err
		}
		if mode == "worker" {
			return s.runStationWorker(req, snapshotName, extraEnv, networkName, state)
		}
		if state != nil && state.Mode == "tcp" && !state.Stopped && state.HostPort != hostPort {
			return fmt.Errorf("stop the lane before changing Station TCP ports")
		}
	}
	if trafficMode != "session" && state != nil {
		split := normalizeTrafficSplitPercent(state.TrafficSplitPercent)
		if split < 100 {
			return fmt.Errorf("Station does not support %d%% canary traffic; use Docker or set traffic split to 100%%", split)
		}
	}
	activeSlot := s.currentActiveSlotWithRuntime(runtime, req.App, req.Env, req.Branch, state)
	nextSlot := nextActiveSlot(activeSlot)
	candidateName := appSlotContainerName(req.App, req.Env, req.Branch, nextSlot)
	// The candidate reuses the slot of a version that may still be draining.
	// End that drain first, or its timer would remove the new candidate.
	if state != nil && activeSlot != "" && normalizeActiveSlot(state.StandbySlot) == nextSlot {
		if state.TrafficMode == "session" && runtime.IsRunning(candidateName) {
			if !req.ForceDrain {
				return fmt.Errorf("previous version still serves live sessions; wait for its drain to finish before deploying again")
			}
			if log != nil {
				log("force-drain: terminating active sessions on slot %s to proceed with deploy", nextSlot)
			}
		} else if log != nil {
			log("slot %s still draining a previous deploy; finishing that drain before reuse", nextSlot)
		}
		lock := s.edgeProxyLock(req.App, req.Env, req.Branch)
		lock.Lock()
		unlock := sync.OnceFunc(lock.Unlock)
		defer unlock()
		if err := s.ensurestationEdgeProxy(log, req.App, req.Env, req.Branch, activeSlot, "", state.ServicePort, firstNonZero(state.HostPort, hostPort), firstNonEmpty(state.Mode, mode), state.TrafficMode, state.PublicHost, false); err != nil {
			return fmt.Errorf("end previous drain: %w", err)
		}
		s.removeSlotContainers(runtime, req.App, req.Env, req.Branch, nextSlot)
		if st, err := s.getAppState(req.App, req.Env, req.Branch); err == nil && st != nil {
			if normalizeActiveSlot(st.StandbySlot) == nextSlot {
				st.StandbySlot = ""
				st.DrainUntil = 0
				st.RolloutStatus = "drained"
				_ = s.saveAppState(st)
				s.broadcastSnapshot()
			}
		}
		unlock()
	}

	if err := s.runSlotContainerWithRuntime(runtime, log, req.App, req.Env, req.Branch, nextSlot, snapshotName, servicePort, networkName, extraEnv, req.stationVolumes...); err != nil {
		return err
	}
	var readyErr error
	if mode == "tcp" {
		readyErr = s.stationTCPReady(candidateName)
	} else {
		readyErr = s.waitForSlotReplicasReady(runtime, log, req.App, req.Env, req.Branch, nextSlot, servicePort, s.rolloutReadyTimeoutDuration(), req.ReadinessPath)
	}
	if err := readyErr; err != nil {
		s.removeSlotContainers(runtime, req.App, req.Env, req.Branch, nextSlot)
		return err
	}
	s.saveImagePort(snapshotName, servicePort)

	// The switch and its state row must change together for the reconciler,
	// drain timers and settings. Released before any drain cleanup starts.
	lock := s.edgeProxyLock(req.App, req.Env, req.Branch)
	lock.Lock()
	unlock := sync.OnceFunc(lock.Unlock)
	defer unlock()
	drainSlot := activeSlot
	if drainSlot != "" && !runtime.IsRunning(appSlotContainerName(req.App, req.Env, req.Branch, drainSlot)) {
		drainSlot = "" // stopped lane: nothing left to drain
	}

	// The readiness wait can be long. Plan the transition from the current
	// row so lane settings saved meanwhile are not overwritten.
	if fresh, err := s.getAppState(req.App, req.Env, req.Branch); err == nil && fresh != nil {
		if mode == "tcp" {
			if err := validateDirect(req, EngineStation, fresh); err != nil {
				s.removeSlotContainers(runtime, req.App, req.Env, req.Branch, nextSlot)
				return err
			}
		}
		state = fresh
	}

	recreateProxy := !runtime.IsRunning(appBaseContainerName(req.App, req.Env, req.Branch)) || activeSlot == ""
	if state != nil {
		prevMode := firstNonEmpty(strings.ToLower(strings.TrimSpace(state.Mode)), "port")
		prevTrafficMode := firstNonEmpty(normalizeTrafficMode(state.TrafficMode), "edge")
		prevHostPort := firstNonZero(state.HostPort, defaultHostPort(req.Env))
		if prevMode != mode || prevHostPort != hostPort || prevTrafficMode != trafficMode || strings.TrimSpace(state.PublicHost) != strings.TrimSpace(req.PublicHost) {
			recreateProxy = true
		}
	}
	if !recreateProxy && edgeProxyPublishedPortChanged(runtime, req.App, req.Env, req.Branch, hostPort, mode, req.PublicHost) {
		recreateProxy = true
	}
	drainUntil := time.Now().Add(s.rolloutDrainDuration()).UnixMilli()
	if trafficMode == "session" {
		drainUntil = time.Now().Add(edgeMaxDrain()).UnixMilli()
	}
	var planned *AppState
	if state != nil {
		copyState := *state
		planned = &copyState
		planned.ActiveSlot, planned.TrafficMode = nextSlot, trafficMode
		planned.Mode, planned.Engine = mode, EngineStation
		if mode != "tcp" && drainSlot != "" && drainSlot != nextSlot {
			planned.StandbySlot, planned.DrainUntil = drainSlot, drainUntil
			if trafficMode == "session" {
				planned.RolloutStatus = "draining"
			}
		} else {
			planned.StandbySlot, planned.DrainUntil, planned.RolloutStatus = "", 0, ""
		}
	}
	switchRoute := func() error {
		return s.ensurestationEdgeProxy(log, req.App, req.Env, req.Branch, nextSlot, drainSlot, servicePort, hostPort, mode, trafficMode, req.PublicHost, recreateProxy)
	}
	var routeErr error
	if planned != nil {
		routeErr = s.applyLaneRollout(planned, switchRoute)
	} else {
		routeErr = switchRoute()
	}
	if routeErr != nil {
		if !strings.Contains(routeErr.Error(), "pending reconciliation") {
			s.removeSlotContainers(runtime, req.App, req.Env, req.Branch, nextSlot)
		}
		return routeErr
	}
	state = planned
	unlock()
	if drainSlot != "" && drainSlot != nextSlot {
		s.broadcastSnapshot()
		if mode == "tcp" {
			s.retireStationTCP(req, activeSlot)
		} else if trafficMode == "session" {
			s.startSessionDrain(req.App, req.Env, req.Branch, nextSlot, activeSlot)
		} else {
			s.cleanupstationStandbySlotAfter(req.App, req.Env, req.Branch, nextSlot, activeSlot, servicePort, hostPort, mode, trafficMode, req.PublicHost, s.rolloutDrainDuration())
		}
	} else if state != nil {
		s.broadcastSnapshot()
	}
	return nil
}

func pruneStationSnapshots(app string, env DeployEnv, branch string, keep ...string) error {
	prefix := stationSnapshotPrefix(app, env, branch)
	// Prune WSL2-native snapshots via the daemon (primary store on Windows).
	if runtime.GOOS == "windows" {
		if agent, err := getStationAgent(); err == nil && agent != nil {
			agent.PruneSnapshots(prefix, keep)
		}
	}
	// Also prune Windows-side store (fallback when daemon was unavailable).
	return pruneLocalStationSnapshots(prefix, keep)
}

// pruneLocalStationSnapshots removes entries from the Windows-side snapshot
// store that match prefix and are not in the keep list.
func pruneLocalStationSnapshots(prefix string, keep []string) error {
	entries, err := os.ReadDir(stationSnapshotStoreDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	keepSet := make(map[string]struct{}, len(keep))
	for _, name := range keep {
		if name = strings.TrimSpace(name); name != "" {
			keepSet[name] = struct{}{}
		}
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || !strings.HasPrefix(name, prefix) {
			continue
		}
		if _, ok := keepSet[name]; !ok {
			_ = os.RemoveAll(stationSnapshotDir(name))
		}
	}
	return nil
}

func streamFileTailSSE(w http.ResponseWriter, r *http.Request, path string, tail int, targetJSON string) error {
	flusher, ok := w.(http.Flusher)
	if !ok {
		return fmt.Errorf("streaming unsupported")
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	var data []byte
	var err error
	for start := time.Now(); ; {
		data, err = os.ReadFile(path)
		if err == nil {
			break
		}
		if time.Since(start) > 10*time.Second {
			return fmt.Errorf("log not found")
		}
		select {
		case <-r.Context().Done():
			return r.Context().Err()
		case <-time.After(200 * time.Millisecond):
		}
	}

	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	startIdx := 0
	if tail > 0 && len(lines) > tail {
		startIdx = len(lines) - tail
	}

	if targetJSON != "" {
		fmt.Fprintf(w, "event: runtime-target\ndata: %s\n\n", targetJSON)
	}
	fmt.Fprint(w, ": stream connected\n\n")
	flusher.Flush()
	for _, line := range lines[startIdx:] {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fmt.Fprintf(w, "data: %s\n\n", line)
	}
	flusher.Flush()

	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("log not found")
	}
	defer f.Close()
	if _, err := f.Seek(int64(len(data)), io.SeekStart); err != nil {
		return err
	}

	reader := bufio.NewReaderSize(f, 64*1024)
	heartbeat := time.NewTicker(10 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return nil
		case <-heartbeat.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		default:
		}

		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			if trimmed != "" {
				fmt.Fprintf(w, "data: %s\n\n", trimmed)
				flusher.Flush()
			}
		}
		if readErr == io.EOF {
			time.Sleep(250 * time.Millisecond)
			continue
		}
		if readErr != nil {
			return readErr
		}
	}
}

func (s *Server) stationRuntimeLogTargets(app string, env DeployEnv, branch string, st *AppState) ([]RuntimeLogTarget, RuntimeLogLaneState, error) {
	runtime := s.runtimeForEngine(EngineStation)
	activeSlot := ""
	standbySlot := ""
	if st != nil {
		standbySlot = normalizeActiveSlot(st.StandbySlot)
	}
	activeSlot = s.currentActiveSlotWithRuntime(runtime, app, env, branch, st)

	targets := make([]RuntimeLogTarget, 0, 6)
	lane := RuntimeLogLaneState{
		AppStopped:  st != nil && st.Stopped,
		ActiveSlot:  activeSlot,
		StandbySlot: standbySlot,
	}
	seen := map[string]struct{}{}
	add := func(target RuntimeLogTarget) {
		if target.ID == "" || target.Container == "" {
			return
		}
		if _, ok := seen[target.ID]; ok {
			return
		}
		target.Engine = EngineStation
		target.Running, target.Available = runtimeLogTargetStatus(runtime, target.Container)
		targets = append(targets, target)
		seen[target.ID] = struct{}{}
	}

	if activeSlot != "" {
		add(RuntimeLogTarget{
			ID:        "live",
			Label:     fmt.Sprintf("Live app (%s)", activeSlot),
			Kind:      "app",
			Container: appSlotContainerName(app, env, branch, activeSlot),
			Live:      true,
			Slot:      activeSlot,
			Image: func() string {
				if st != nil {
					return st.CurrentImage
				}
				return ""
			}(),
		})
	}
	if standbySlot != "" && standbySlot != activeSlot {
		add(RuntimeLogTarget{
			ID:        "standby",
			Label:     fmt.Sprintf("Standby app (%s)", standbySlot),
			Kind:      "app",
			Container: appSlotContainerName(app, env, branch, standbySlot),
			Slot:      standbySlot,
			Image: func() string {
				if st != nil {
					return st.PreviousImage
				}
				return ""
			}(),
		})
	}
	for _, slot := range []string{"blue", "green"} {
		if slot == activeSlot || slot == standbySlot {
			continue
		}
		name := appSlotContainerName(app, env, branch, slot)
		if runtime.ContainerExists(name) {
			add(RuntimeLogTarget{
				ID:        "slot:" + slot,
				Label:     fmt.Sprintf("App slot (%s)", slot),
				Kind:      "app",
				Container: name,
				Slot:      slot,
				Image: func() string {
					if st != nil {
						return st.CurrentImage
					}
					return ""
				}(),
			})
		}
	}
	add(RuntimeLogTarget{
		ID:        "proxy",
		Label:     "Edge proxy",
		Kind:      "proxy",
		Container: appBaseContainerName(app, env, branch),
	})
	services, err := s.getProjectServices(app, string(env), branch)
	if err == nil {
		sort.Slice(services, func(i, j int) bool {
			return services[i].Name < services[j].Name
		})
		for _, svc := range services {
			add(RuntimeLogTarget{
				ID:        "service:" + svc.Name,
				Label:     fmt.Sprintf("Service: %s", svc.Name),
				Kind:      "service",
				Container: svc.Container,
				Service:   svc.Name,
				Image:     svc.Image,
			})
		}
	}
	for _, target := range targets {
		if !target.Running {
			continue
		}
		lane.HasRunningTarget = true
		if target.Kind == "app" {
			lane.AppRunning = true
		}
	}

	switch {
	case lane.AppStopped:
		lane.OfflineReason = "This app lane is currently off. Start or redeploy it to resume runtime logs."
	case !lane.AppRunning && activeSlot != "":
		lane.OfflineReason = fmt.Sprintf("Relay cannot find a running station container for the live %s app slot.", activeSlot)
	case !lane.AppRunning:
		lane.OfflineReason = "Relay cannot find a running station app container for this lane."
	}

	return targets, lane, nil
}
