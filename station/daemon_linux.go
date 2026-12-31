//go:build linux

package main

// Station daemon — persistent HTTP service running inside WSL2.
//
// relayd on Windows starts this once via a detached wsl.exe call and then
// communicates over 127.0.0.1:<port> (WSL2 auto-forwards TCP to Windows) for
// all build and snapshot operations.  This eliminates the per-operation
// wsl.exe spawn cost and the WSL VM cold-boot lag.
//
// Protocol for POST /build-dockerfile (streaming):
//   L:<text>   — a log line from the build (written to the caller's logw)
//   M:<json>   — final manifest on success (JSON of BuildManifest)
//   E:<msg>    — fatal build error
//
// All other endpoints use plain JSON request/response bodies.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	hdrContentType = "Content-Type"
	mimeJSON       = "application/json"
	msgNotAllowed  = "method not allowed"
	msgBadRequest  = "bad request: "
	msgAppRequired = "app is required"
)

// ─── request / response types ─────────────────────────────────────────────────

type daemonBuildReq struct {
	Dockerfile   string `json:"dockerfile"`
	ContextDir   string `json:"context_dir"`
	SnapshotName string `json:"snapshot_name"`
}

type daemonSnapshotSaveReq struct {
	Name   string `json:"name"`
	SrcDir string `json:"src_dir"`
}

type daemonPruneReq struct {
	Prefix string   `json:"prefix"`
	Keep   []string `json:"keep"`
}

// ─── container run / stop ─────────────────────────────────────────────────────

type daemonRunContainerReq struct {
	AppArmor   string   `json:"apparmor,omitempty"`
	UserNS     string   `json:"userns,omitempty"`
	App        string   `json:"app"`
	Image      string   `json:"image"`
	Command    []string `json:"command,omitempty"`
	Env        []string `json:"env,omitempty"` // KEY=VALUE pairs
	Volumes    []string `json:"volumes,omitempty"`
	ExtraHosts []string `json:"extra_hosts,omitempty"`
	NetMode    string   `json:"net_mode,omitempty"`
	Restart    string   `json:"restart,omitempty"`
	Port       int      `json:"port,omitempty"`

	Network      string   `json:"network,omitempty"`
	CPUs         string   `json:"cpus,omitempty"`        // Docker --cpus, e.g. "0.5"
	Memory       string   `json:"memory,omitempty"`      // Docker --memory, e.g. "512m"
	MemorySwap   string   `json:"memory_swap,omitempty"` // Docker --memory-swap
	PidsLimit    int      `json:"pids_limit,omitempty"`
	CPUWeight    int      `json:"cpu_weight,omitempty"`
	User         string   `json:"user,omitempty"`
	ReadOnly     bool     `json:"read_only,omitempty"`
	Tmpfs        []string `json:"tmpfs,omitempty"`
	CapDrop      []string `json:"cap_drop,omitempty"`
	CapAdd       []string `json:"cap_add,omitempty"`
	AllowPrivEsc bool     `json:"allow_privilege_escalation,omitempty"`
	StopGraceMS  int      `json:"stop_grace_ms,omitempty"`
	PortForward  bool     `json:"port_forward,omitempty"` // also expose on 127.0.0.1:port (needs iptables)
	Publish      bool     `json:"publish,omitempty"`      // relay a pre-forwarded loopback port to the container
}

type daemonRunContainerResp struct {
	ID       string             `json:"id"`
	PID      int                `json:"pid"`
	Port     int                `json:"port"`
	IP       string             `json:"ip,omitempty"`
	HostPort int                `json:"host_port,omitempty"` // published loopback port
	PhasesUS map[string]float64 `json:"phases_us,omitempty"`
}

type daemonStopAppReq struct {
	App string `json:"app"`
}

// ─── proxy ────────────────────────────────────────────────────────────────────

type daemonProxyReq struct {
	StandbyWeight      *int     `json:"standby_weight,omitempty"`
	ExpectedGeneration *uint64  `json:"expected_generation,omitempty"`
	App                string   `json:"app"`
	Port               int      `json:"port,omitempty"`
	Transport          string   `json:"transport,omitempty"`
	ActiveUpstreams    []string `json:"active_upstreams,omitempty"`
	StandbyUpstreams   []string `json:"standby_upstreams,omitempty"`
	ActiveUpstream     string   `json:"active_upstream"`
	StandbyUpstream    string   `json:"standby_upstream,omitempty"`
	ActiveSlot         string   `json:"active_slot,omitempty"`
	StandbySlot        string   `json:"standby_slot,omitempty"`
	TrafficMode        string   `json:"traffic_mode,omitempty"`
	CookieName         string   `json:"cookie_name,omitempty"`
	PublicHost         string   `json:"public_host,omitempty"`
	AuthURL            string   `json:"auth_url,omitempty"`
	SessionURL         string   `json:"session_url,omitempty"`
	SessionToken       string   `json:"session_token,omitempty"`
	AccessPolicy       string   `json:"access_policy,omitempty"`
	IPAllowlist        string   `json:"ip_allowlist,omitempty"`
	TrustForwarded     bool     `json:"trust_forwarded,omitempty"`
	ClearStandby       bool     `json:"clear_standby,omitempty"`
	ClearPublicHost    bool     `json:"clear_public_host,omitempty"`
}

type daemonProxyStartResp struct {
	Port int `json:"port"`
	PID  int `json:"pid"`
}

// ─── entry point ──────────────────────────────────────────────────────────────

// cmdDaemon starts the station HTTP daemon.  portFile receives the chosen port
// number so the Windows side can read it via a single wslRun call and dial
// directly over TCP.
func cmdDaemon(portFile string) {
	if portFile == "" {
		portFile = "/tmp/relay-station-agent.port"
	}
	release, err := openDaemonStorage()
	if err != nil {
		die("daemon storage: %v", err)
	}
	defer release()

	mux := http.NewServeMux()
	mux.HandleFunc("/health", daemonHealth)
	mux.HandleFunc("/build-dockerfile", daemonBuild)
	mux.HandleFunc("GET /volume/{name}", daemonVolume)
	mux.HandleFunc("DELETE /volume/{name}", daemonVolume)
	mux.HandleFunc("/snapshot/save", daemonSnapshotSave)
	mux.HandleFunc("/snapshot/", daemonSnapshotByName) // manifest + delete + exists
	mux.HandleFunc("/snapshots", daemonListSnapshots)
	mux.HandleFunc("/snapshots/prune", daemonPruneSnapshots)
	mux.HandleFunc("/container/run", daemonContainerRun)
	mux.HandleFunc("HEAD /container/running", daemonContainerRunning)
	mux.HandleFunc("POST /container/wait-ready", daemonContainerWaitReady)
	mux.HandleFunc("GET /container/stats", daemonContainerStats)
	mux.HandleFunc("GET /container/logs", daemonContainerLogs)
	mux.HandleFunc("GET /stats", daemonStats)
	mux.HandleFunc("/container/stop", daemonContainerStop)
	mux.HandleFunc("/proxy/start", daemonProxyStart)
	mux.HandleFunc("HEAD /proxy/running", func(w http.ResponseWriter, r *http.Request) {
		app := r.URL.Query().Get("app")
		if app == "" || app == "." || app == ".." || filepath.Base(app) != app {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		rec := loadSlotRecord(app)
		if rec == nil || !isProxyProcess(rec) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("X-Station-Generation", strconv.FormatUint(rec.Generation, 10))
		w.Header().Set("X-Station-Port", strconv.Itoa(rec.ProxyPort))
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/proxy/swap", daemonProxySwap)
	mux.HandleFunc("/proxy/stop", daemonProxyStop)
	handler := http.MaxBytesHandler(requireAuth(mux), 8<<20)

	// Pre-forwarded publish ports matter only to a Windows host, which
	// reaches the daemon over TCP.
	poolSize := publishPoolSize()
	if os.Getenv("STATION_TCP") == "0" {
		poolSize = 0
	}
	initPublishPool(poolSize)
	if os.Getuid() == 0 {
		reconcileOnStart()
		if egressForwardEnabled() {
			go keepEgressForward()
		}
	}

	// Primary endpoint: a Unix socket readable by root (or STATION_SOCKET_GROUP).
	sockPath := strings.TrimSpace(os.Getenv("STATION_SOCKET"))
	if sockPath == "" && os.Getuid() == 0 {
		sockPath = "/run/station/station.sock"
	}
	errc := make(chan error, 2)
	if sockPath != "" && sockPath != "off" {
		_ = os.MkdirAll(filepath.Dir(sockPath), 0755)
		if st, err := os.Lstat(sockPath); err == nil {
			if st.Mode()&os.ModeSocket == 0 {
				die("refusing to replace a non-socket at %s", sockPath)
			}
			if c, e := net.DialTimeout("unix", sockPath, time.Second); e == nil {
				c.Close()
				die("socket already in use: %s", sockPath)
			} else if !errors.Is(e, unix.ECONNREFUSED) {
				die("socket check: %v", e)
			}
			if err = os.Remove(sockPath); err != nil {
				die("remove stale socket: %v", err)
			}
		}
		old := unixUmask(0o177)
		ul, err := net.Listen("unix", sockPath)
		unixUmask(old)
		if err != nil {
			fmt.Fprintln(os.Stderr, "[station-daemon] unix listen:", err)
			os.Exit(1)
		}
		applySocketGroup(sockPath)
		fmt.Printf("[station-daemon] pid=%d socket=%s\n", os.Getpid(), sockPath)
		go func() {
			errc <- (&http.Server{ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 90 * time.Second, Handler: handler}).Serve(ul)
		}()
	}

	// TCP endpoint for the Windows host (WSL forwards 127.0.0.1). Every request
	// except /health needs the bearer token from the token file.
	if os.Getenv("STATION_TCP") != "0" {
		tokenPath := strings.TrimSpace(os.Getenv("STATION_TOKEN_FILE"))
		if tokenPath == "" {
			tokenPath = filepath.Join(filepath.Dir(portFile), "relay-station-agent.token")
		}
		tok, err := loadOrCreateToken(tokenPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, "[station-daemon] token:", err)
			os.Exit(1)
		}
		daemonToken = tok
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			fmt.Fprintln(os.Stderr, "[station-daemon] listen:", err)
			os.Exit(1)
		}
		port := l.Addr().(*net.TCPAddr).Port
		_ = os.MkdirAll(filepath.Dir(portFile), 0755)
		if writeErr := atomicWriteFile(portFile, []byte(strconv.Itoa(port)), 0644); writeErr != nil {
			fmt.Fprintf(os.Stderr, "[station-daemon] write port file: %v\n", writeErr)
		}
		fmt.Printf("[station-daemon] pid=%d port=%d token-file=%s\n", os.Getpid(), port, tokenPath)
		srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 90 * time.Second, Handler: handler, ConnContext: func(ctx context.Context, _ net.Conn) context.Context {
			return context.WithValue(ctx, ctxTCP, true)
		}}
		go func() { errc <- srv.Serve(l) }()
	}
	if err := <-errc; err != nil {
		fmt.Fprintln(os.Stderr, "[station-daemon] serve:", err)
	}
}

// ─── handlers ─────────────────────────────────────────────────────────────────

func daemonHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set(hdrContentType, mimeJSON)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":              true,
		"features":        []string{"wait-ready", "publish", "limits", "stats", "logs", "route-pools-v1", "volumes", "egress-forward"},
		"storage_warning": storageWarning,
	})
}

// daemonVolume reports (204 or 404) or deletes a named volume.
func daemonVolume(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !isNamedVolumeSource(name) || !validProxyApp(safeStateName(name)) {
		http.Error(w, "invalid volume name", http.StatusBadRequest)
		return
	}
	volumeCreateMu.Lock() // a launch resolves its volumes under the same lock
	defer volumeCreateMu.Unlock()
	path := managedVolumePath(name)
	if info, err := os.Lstat(path); err != nil || !info.IsDir() {
		http.Error(w, "volume not found", http.StatusNotFound)
		return
	}
	if r.Method == http.MethodGet {
		// The caller asks whether data exists; an empty directory holds none.
		if entries, err := os.ReadDir(path); err == nil && len(entries) == 0 {
			http.Error(w, "volume not found", http.StatusNotFound)
			return
		}
	}
	if r.Method == http.MethodDelete {
		for _, rec := range allRecords() {
			for _, v := range rec.Volumes {
				source, _ := splitVolumeSpec(v)
				if isNamedVolumeSource(source) { // records keep the requested name
					source = managedVolumePath(source)
				}
				if filepath.Clean(source) == path {
					http.Error(w, "volume is used by "+rec.App, http.StatusConflict)
					return
				}
			}
		}
		if err := os.RemoveAll(path); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// daemonBuild handles POST /build-dockerfile.
// Builds the Dockerfile inside WSL2 native storage, saves the snapshot, and
// streams progress back to the caller using the L:/M:/E: line protocol.
func daemonBuild(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, msgNotAllowed, http.StatusMethodNotAllowed)
		return
	}
	var req daemonBuildReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, msgBadRequest+err.Error(), http.StatusBadRequest)
		return
	}
	if req.Dockerfile == "" || req.ContextDir == "" || !validSnapshotName(req.SnapshotName) {
		http.Error(w, "dockerfile, context_dir and snapshot_name required", http.StatusBadRequest)
		return
	}

	w.Header().Set(hdrContentType, "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-cache")
	daemonFlush(w)

	// Build to a temp dir inside the WSL2 filesystem so all I/O stays on ext4.
	outDir := filepath.Join(stateBaseDir(), "daemon-builds", randID())
	_ = os.RemoveAll(outDir)
	if err := os.MkdirAll(outDir, 0755); err != nil {
		daemonErr(w, "create build dir: "+err.Error())
		return
	}
	defer os.RemoveAll(outDir)

	logw := &daemonLineWriter{w: w, prefix: "L:"}
	logf := func(format string, args ...any) {
		_, _ = fmt.Fprintf(logw, format+"\n", args...)
	}

	// Pre-sync the build context from the slow 9P /mnt/ bridge to WSL2-native
	// ext4 storage so that Dockerfile COPY instructions read at full speed.
	// rsync makes this incremental on repeated builds; cp -a is the fallback.
	contextDir := req.ContextDir
	if strings.HasPrefix(req.ContextDir, "/mnt/") {
		if synced, syncErr := syncContextToNative(r.Context(), req.ContextDir, logw); syncErr == nil {
			contextDir = synced
		} else {
			fmt.Fprintf(logw, "[context-sync] warn: %v — using original path\n", syncErr)
		}
	}

	manifest, err := BuildDockerfile(r.Context(), req.Dockerfile, contextDir, outDir, logf, logw)
	if err != nil {
		daemonErr(w, "build: "+err.Error())
		return
	}

	// Build output and snapshots share the same store. Publish once, without
	// traversing the rootfs or exposing a partially copied image.
	if err := publishBuild(outDir, snapshotStore(), req.SnapshotName); err != nil {
		daemonErr(w, "snapshot save: "+err.Error())
		return
	}

	data, _ := json.Marshal(manifest)
	_, _ = fmt.Fprintf(w, "M:%s\n", data)
	daemonFlush(w)
}

func daemonSnapshotSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, msgNotAllowed, http.StatusMethodNotAllowed)
		return
	}
	var req daemonSnapshotSaveReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if !validSnapshotName(req.Name) {
		http.Error(w, "invalid snapshot name", 400)
		return
	}
	if err := saveSnapshot(req.Name, req.SrcDir); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// daemonSnapshotByName handles:
//
//	GET    /snapshot/<name>            — 200 if exists, 404 if not
//	GET    /snapshot/<name>/manifest   — return manifest JSON
//	DELETE /snapshot/<name>            — remove snapshot
func daemonSnapshotByName(w http.ResponseWriter, r *http.Request) {
	tail := strings.TrimPrefix(r.URL.Path, "/snapshot/")
	if !validSnapshotName(strings.TrimSuffix(tail, "/manifest")) {
		http.Error(w, "invalid snapshot name", 400)
		return
	}

	if name, ok := strings.CutSuffix(tail, "/manifest"); ok {
		dir, err := snapshotDirectory(name)
		if err != nil || r.Method != http.MethodGet {
			http.Error(w, "manifest not found", 404)
			return
		}
		manifest := filepath.Join(dir, "station-manifest.json")
		if info, err := os.Lstat(manifest); err != nil || !info.Mode().IsRegular() {
			http.Error(w, "invalid manifest", 404)
			return
		}
		data, err := os.ReadFile(manifest)
		if err != nil {
			http.Error(w, "manifest not found", http.StatusNotFound)
			return
		}
		w.Header().Set(hdrContentType, mimeJSON)
		_, _ = w.Write(data)
		return
	}

	name := tail
	if name == "" {
		http.Error(w, "snapshot name required", http.StatusBadRequest)
		return
	}

	switch r.Method {
	case http.MethodDelete:
		if err := os.RemoveAll(snapshotPath(name)); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		if _, err := snapshotDirectory(name); err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	default:
		http.Error(w, msgNotAllowed, http.StatusMethodNotAllowed)
	}
}

func daemonListSnapshots(w http.ResponseWriter, _ *http.Request) {
	entries, _ := os.ReadDir(snapshotStore())
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() && validSnapshotName(e.Name()) {
			names = append(names, e.Name())
		}
	}
	w.Header().Set(hdrContentType, mimeJSON)
	_ = json.NewEncoder(w).Encode(map[string][]string{"names": names})
}

func daemonPruneSnapshots(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, msgNotAllowed, http.StatusMethodNotAllowed)
		return
	}
	var req daemonPruneReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if !validSnapshotName(req.Prefix) {
		http.Error(w, "invalid prefix", 400)
		return
	}
	keepSet := make(map[string]struct{}, len(req.Keep))
	for _, k := range req.Keep {
		if k = strings.TrimSpace(k); k != "" {
			keepSet[k] = struct{}{}
		}
	}
	entries, _ := os.ReadDir(snapshotStore())
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if !validSnapshotName(name) || !strings.HasPrefix(name, req.Prefix) {
			continue
		}
		if _, ok := keepSet[name]; ok {
			continue
		}
		if err := os.RemoveAll(snapshotPath(name)); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

// ─── streaming helpers ────────────────────────────────────────────────────────

// daemonLineWriter prefixes every written line with prefix and flushes after
// each write so the Windows client sees live build output.
type daemonLineWriter struct {
	w      http.ResponseWriter
	prefix string
}

func (d *daemonLineWriter) Write(p []byte) (int, error) {
	lines := strings.SplitAfter(string(p), "\n")
	for _, line := range lines {
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			continue
		}
		if _, err := fmt.Fprintf(d.w, "%s%s\n", d.prefix, trimmed); err != nil {
			// HTTP client disconnected — discard remaining output so the build
			// process doesn't block waiting for its stdout pipe to drain.
			return len(p), nil
		}
	}
	daemonFlush(d.w)
	return len(p), nil
}

func daemonFlush(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func daemonErr(w http.ResponseWriter, msg string) {
	_, _ = fmt.Fprintf(w, "E:%s\n", strings.ReplaceAll(msg, "\n", " "))
	daemonFlush(w)
}

// ─── context pre-sync ────────────────────────────────────────────────────────

// syncContextToNative copies src (a /mnt/ 9P path) to WSL2-native storage so
// Dockerfile COPY instructions read from ext4 instead of the slow 9P bridge.
// Uses rsync for incremental copies when available, cp -a as fallback.
func syncContextToNative(ctx context.Context, src string, logw io.Writer) (string, error) {
	key := strings.NewReplacer("/", "_", ":", "_", " ", "_").Replace(strings.TrimPrefix(src, "/"))
	dst := filepath.Join(stateBaseDir(), "build-contexts", key)
	fmt.Fprintf(logw, "[context-sync] syncing %s → %s\n", src, dst)

	if _, err := exec.LookPath("rsync"); err == nil {
		if err := os.MkdirAll(dst, 0755); err != nil {
			return "", fmt.Errorf("mkdir build-context dst: %w", err)
		}
		cmd := exec.CommandContext(ctx, "rsync", "-a", "--delete", src+"/", dst+"/")
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("rsync: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		return dst, nil
	}

	// Fallback: full copy each time (cp -a available everywhere on Linux).
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return "", fmt.Errorf("mkdir parent: %w", err)
	}
	_ = os.RemoveAll(dst)
	cmd := exec.CommandContext(ctx, "cp", "-a", src, dst)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("cp: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return dst, nil
}

// ─── container run / stop ────────────────────────────────────────────────────

func daemonContainerRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, msgNotAllowed, http.StatusMethodNotAllowed)
		return
	}
	var req daemonRunContainerReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, msgBadRequest+err.Error(), http.StatusBadRequest)
		return
	}
	if req.App == "" {
		http.Error(w, msgAppRequired, http.StatusBadRequest)
		return
	}
	if req.Image == "" {
		http.Error(w, "image is required", http.StatusBadRequest)
		return
	}
	resp, err := runContainerForDaemon(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set(hdrContentType, mimeJSON)
	_ = json.NewEncoder(w).Encode(resp)
}

// runContainerForDaemon starts a container and supervises it in-process.
func runContainerForDaemon(req daemonRunContainerReq) (*daemonRunContainerResp, error) {
	t0 := time.Now()
	id := randID()
	// Record the intent before creating anything. If the daemon dies before it
	// answers, the next one removes everything that belongs to this ID.
	if err := saveRecord(&ContainerRecord{ID: id, App: req.App, Starting: true}); err != nil {
		removeUnacknowledged(id)
		return nil, fmt.Errorf("save state: %w", err)
	}
	rec, err := buildContainerRecord(id, req)
	if err != nil {
		removeUnacknowledged(id)
		return nil, err
	}
	tRecord := time.Since(t0)
	cleanup := func() {
		forgetContainerNetwork(rec)
		if req.Port == 0 {
			releasePort(req.App)
		}
		_ = os.RemoveAll(filepath.Join(runBaseDir(), "etc", id))
		releaseImageRootfs(rec)
		_ = os.RemoveAll(containerDir(id))
	}
	if err := prepareNetworkEnv(rec); err != nil {
		cleanup()
		return nil, fmt.Errorf("network: %w", err)
	}
	if err := os.MkdirAll(containerDir(id), 0700); err != nil {
		cleanup()
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	lf, createErr := os.OpenFile(logPath(id), os.O_CREATE|os.O_WRONLY|os.O_TRUNC|os.O_APPEND, 0600)
	if createErr != nil {
		cleanup()
		return nil, fmt.Errorf("create log: %w", createErr)
	}
	tPrep := time.Since(t0)
	res, spawnErr := spawnContainer(rec, nil, lf, lf)
	_ = lf.Close()
	if spawnErr != nil {
		cleanup()
		return nil, fmt.Errorf("spawn: %w", spawnErr)
	}
	rec.PID = res.PID
	rec.Started = time.Now()
	// A failure before adoption still owns the child and pidfd.
	abort := func() {
		if res.PidFD >= 0 {
			defer unix.Close(res.PidFD)
		}
		_ = res.Cmd.Process.Kill()
		_ = res.Cmd.Wait()
		if rec.Cgroup {
			_ = cgroupKill(rec.ID, 2*time.Second)
		}
		if rec.PublishedPort > 0 {
			publisher.release(rec.PublishedPort)
		}
		cleanup()
	}
	if req.PortForward && rec.IP != "" {
		if err := addPortForward(rec.Port, rec.IP); err == nil {
			rec.PortForward = true
		} else {
			abort()
			return nil, fmt.Errorf("port-forward: %w", err)
		}
	}
	if req.Publish && rec.IP != "" && rec.Port > 0 {
		hp, err := publisher.acquire(net.JoinHostPort(rec.IP, strconv.Itoa(rec.Port)), 0)
		if err != nil {
			abort()
			return nil, err
		}
		rec.PublishedPort = hp
	}
	tSave := time.Now()
	if err := saveRecord(rec); err != nil {
		abort()
		return nil, fmt.Errorf("save state: %w", err)
	}
	cmd := res.Cmd
	adopt(rec, res.PidFD, func() (int, error) { return waitCmd(cmd) })
	phases := map[string]float64{
		"record":  us(tRecord),
		"prepare": us(tPrep - tRecord),
		"save":    us(time.Since(tSave)),
		"total":   us(time.Since(t0)),
	}
	for k, v := range res.Phases {
		phases[k] = us(v)
	}
	return &daemonRunContainerResp{ID: id, PID: res.PID, Port: rec.Port, IP: rec.IP, HostPort: rec.PublishedPort, PhasesUS: phases}, nil
}

func us(d time.Duration) float64 { return float64(d.Nanoseconds()) / 1e3 }

// buildContainerRecord prepares a ContainerRecord from a run request without
// spawning the process — allocates port, loads manifest, builds env map.
func buildContainerRecord(id string, req daemonRunContainerReq) (*ContainerRecord, error) {
	tr := newTracer("record " + id)
	if req.UserNS != "" && req.UserNS != "host" {
		return nil, fmt.Errorf("requested user namespace mode %q is unavailable on the privileged daemon", req.UserNS)
	}
	if profile := os.Getenv("STATION_APPARMOR_PROFILE"); profile != "" {
		if req.AppArmor != "" && profile != req.AppArmor {
			return nil, fmt.Errorf("AppArmor profile conflicts with daemon policy")
		}
		req.AppArmor = profile
	}
	extraEnv, cmdArgs, workDir, err := resolveImageMeta(&req)
	if err != nil {
		return nil, err
	}
	tr.mark("image-meta")

	dir, isOverlay, err := prepareImageRootfs(req.Image, id)
	if err != nil {
		return nil, fmt.Errorf("image rootfs: %w", err)
	}
	tr.mark("rootfs-dirs")
	defer tr.mark("ports+volumes")

	cleanupRootfs := func() {
		releaseImageRootfs(&ContainerRecord{WorkDir: imageWorkPath(id, isOverlay), OverlayActive: isOverlay})
	}

	port := req.Port
	if port == 0 {
		if req.App != "" {
			port, err = allocPort(req.App)
		} else {
			port, err = findFreePort()
		}
		if err != nil {
			cleanupRootfs()
			return nil, fmt.Errorf("port alloc: %w", err)
		}
	}

	resolvedVolumes, err := resolveVolumeSpecsForUser(req.Volumes, req.User)
	if err != nil {
		cleanupRootfs()
		return nil, fmt.Errorf("volumes: %w", err)
	}
	limits, err := requestLimits(req)
	if err != nil {
		cleanupRootfs()
		return nil, err
	}

	env := buildContainerEnv(id, req.App, port, workDir, resolvedVolumes, req.ExtraHosts, extraEnv)
	return &ContainerRecord{
		Network: strings.TrimSpace(req.Network),
		Limits:  limits,
		User:    strings.TrimSpace(req.User), AppArmor: req.AppArmor,
		ReadOnly:      req.ReadOnly,
		Tmpfs:         req.Tmpfs,
		CapDrop:       req.CapDrop,
		CapAdd:        req.CapAdd,
		AllowPrivEsc:  req.AllowPrivEsc,
		StopGraceMS:   req.StopGraceMS,
		ID:            id,
		App:           req.App,
		Dir:           dir,
		Command:       cmdArgs,
		Port:          port,
		Env:           env,
		UserEnv:       extraEnv,
		Started:       time.Now(),
		RestartPolicy: req.Restart,
		Volumes:       req.Volumes,
		ExtraHosts:    req.ExtraHosts,
		NetMode:       req.NetMode,
		Image:         req.Image,
		ContainerCwd:  workDir,
		NetworkKey:    containerNetworkKey(req.App, id),
		OverlayActive: isOverlay,
		WorkDir:       imageWorkPath(id, isOverlay),
	}, nil
}

// requestLimits converts Docker-style limit strings.
func requestLimits(req daemonRunContainerReq) (ResourceLimits, error) {
	var lim ResourceLimits
	var err error
	if lim.CPUs, err = parseCPUs(req.CPUs); err != nil {
		return lim, err
	}
	if lim.MemoryBytes, err = parseMemory(req.Memory); err != nil {
		return lim, err
	}
	if lim.MemoryBytes < 0 {
		lim.MemoryBytes = 0
	}
	if req.MemorySwap != "" {
		if lim.MemorySwapBytes, err = parseMemory(req.MemorySwap); err != nil {
			return lim, err
		}
	}
	if req.PidsLimit < -1 || req.CPUWeight < 0 || req.CPUWeight > 10000 {
		return lim, fmt.Errorf("invalid pids limit or CPU weight")
	}
	if lim.MemorySwapBytes > 0 && (lim.MemoryBytes == 0 || lim.MemorySwapBytes < lim.MemoryBytes) {
		return lim, fmt.Errorf("memory plus swap must include the memory limit")
	}
	lim.PidsLimit = req.PidsLimit
	lim.CPUWeight = req.CPUWeight
	return lim, nil
}

// resolveImageMeta loads the image manifest and merges req.Env on top.
func resolveImageMeta(req *daemonRunContainerReq) (extraEnv map[string]string, cmdArgs []string, workDir string, err error) {
	manifest, loadErr := loadImageManifest(req.Image)
	if loadErr != nil {
		return nil, nil, "", fmt.Errorf("image manifest: %w", loadErr)
	}
	extraEnv = make(map[string]string, len(manifest.Env))
	for k, v := range manifest.Env {
		extraEnv[k] = v
	}
	if strings.TrimSpace(req.User) == "" {
		req.User = manifest.User
	}
	workDir = strings.TrimSpace(manifest.WorkDir)
	cmdArgs = append([]string(nil), req.Command...)
	if len(cmdArgs) == 0 {
		cmdArgs = append(manifest.Entrypoint, manifest.Cmd...)
	}
	if len(cmdArgs) == 0 {
		return nil, nil, "", fmt.Errorf("image %q has no default command", req.Image)
	}
	// Per-request env overrides take precedence over manifest env.
	for _, pair := range req.Env {
		if k, v, ok := splitEnvPair(pair); ok {
			extraEnv[k] = v
		}
	}
	return extraEnv, cmdArgs, workDir, nil
}

// buildContainerEnv constructs the full env map injected into the container.
func buildContainerEnv(id, app string, port int, workDir string, volumes, extraHosts []string, extra map[string]string) map[string]string {
	env := map[string]string{"PORT": strconv.Itoa(port), "CONTAINER_ID": id}
	if app != "" {
		env["APP_NAME"] = app
	}
	if len(volumes) > 0 {
		env["CONTAINER_VOLUMES"] = strings.Join(volumes, ",")
	}
	if len(extraHosts) > 0 {
		env["CONTAINER_EXTRA_HOSTS"] = strings.Join(extraHosts, ",")
	}
	if workDir != "" {
		env["CONTAINER_WORKDIR"] = workDir
	}
	if len(extra) > 0 {
		keys := mergeContainerExtraEnv(env, extra)
		env["CONTAINER_FORWARD_ENV"] = strings.Join(keys, ",")
	}
	return env
}

func daemonContainerStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, msgNotAllowed, http.StatusMethodNotAllowed)
		return
	}
	var req daemonStopAppReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, msgBadRequest+err.Error(), http.StatusBadRequest)
		return
	}
	if req.App == "" {
		http.Error(w, msgAppRequired, http.StatusBadRequest)
		return
	}

	// Stop the edge proxy for this app if running.
	if err := stopProxyListener(req.App); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Stop all containers belonging to this app, concurrently.
	var wg sync.WaitGroup
	for _, rec := range allRecords() {
		if rec.App != req.App || rec.Starting { // its launch request owns it
			continue
		}
		wg.Add(1)
		go func(rec *ContainerRecord) {
			defer wg.Done()
			stopContainerRecord(rec)
		}(rec)
	}
	wg.Wait()
	releasePort(req.App)
	w.WriteHeader(http.StatusOK)
}

// ─── proxy start / swap / stop ───────────────────────────────────────────────

func daemonProxyStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, msgNotAllowed, http.StatusMethodNotAllowed)
		return
	}
	var req daemonProxyReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, msgBadRequest+err.Error(), http.StatusBadRequest)
		return
	}
	if !validProxyApp(req.App) {
		http.Error(w, msgAppRequired, http.StatusBadRequest)
		return
	}
	unlock, lockErr := lockProxy(req.App)
	if lockErr != nil {
		http.Error(w, lockErr.Error(), 500)
		return
	}
	defer unlock()
	if strings.TrimSpace(req.ActiveUpstream) == "" {
		http.Error(w, "active_upstream is required", http.StatusBadRequest)
		return
	}

	if old := loadProxyIdentity(req.App); old != nil && isProxyProcess(old) {
		if loadSlotRecord(req.App) != nil {
			http.Error(w, "proxy already running", 409)
			return
		}
		// Its journal is unreadable, so it can never switch again. This request
		// carries a complete route: replace the listener.
		daemonLog("proxy %s: replacing listener with unreadable route journal", req.App)
		_ = killProcess(old.PID)
	}
	if req.Transport != "" && req.Transport != "tcp" && req.Transport != "http" {
		http.Error(w, "unsupported proxy transport", 400)
		return
	}
	port := req.Port
	if port == 0 {
		var err error
		port, err = findFreePort()
		if err != nil {
			http.Error(w, "find free port: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}

	rec := normalizeSlotRecord(&SlotRecord{
		App:              req.App,
		ProxyPort:        port,
		Transport:        req.Transport,
		ActiveUpstreams:  req.ActiveUpstreams,
		StandbyUpstreams: req.StandbyUpstreams,
		ActiveUpstream:   strings.TrimSpace(req.ActiveUpstream),
		StandbyUpstream:  strings.TrimSpace(req.StandbyUpstream),
		ActiveSlot:       firstProxyValue(normalizeProxySlot(req.ActiveSlot), "blue"),
		StandbySlot:      normalizeProxySlot(req.StandbySlot),
		TrafficMode:      firstProxyValue(normalizeProxyTrafficMode(req.TrafficMode), "edge"),
		CookieName:       firstProxyValue(strings.TrimSpace(req.CookieName), "station_slot"),
		PublicHost:       strings.TrimSpace(req.PublicHost),
		AuthURL:          strings.TrimSpace(req.AuthURL),
		SessionURL:       strings.TrimSpace(req.SessionURL),
		SessionToken:     strings.TrimSpace(req.SessionToken),
		AccessPolicy:     strings.TrimSpace(req.AccessPolicy),
		IPAllowlist:      req.IPAllowlist,
		TrustForwarded:   req.TrustForwarded,
	})
	if req.StandbyWeight != nil {
		rec.StandbyWeight = *req.StandbyWeight
	}
	if err := validateRoute(rec); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	if err := launchProxy(rec); err != nil {
		// Unacknowledged, so a later daemon start must not bring it up.
		_ = os.RemoveAll(proxyDir(req.App))
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	w.Header().Set(hdrContentType, mimeJSON)
	_ = json.NewEncoder(w).Encode(daemonProxyStartResp{Port: port, PID: rec.PID})
}

func daemonProxySwap(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, msgNotAllowed, http.StatusMethodNotAllowed)
		return
	}
	var req daemonProxyReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, msgBadRequest+err.Error(), http.StatusBadRequest)
		return
	}
	if !validProxyApp(req.App) {
		http.Error(w, msgAppRequired, http.StatusBadRequest)
		return
	}
	unlock, lockErr := lockProxy(req.App)
	if lockErr != nil {
		http.Error(w, lockErr.Error(), 500)
		return
	}
	defer unlock()
	rec := loadSlotRecord(req.App)
	if rec == nil {
		http.Error(w, "no proxy for app "+req.App, http.StatusNotFound)
		return
	}
	if req.ExpectedGeneration != nil && *req.ExpectedGeneration != rec.Generation {
		http.Error(w, "stale route generation", 409)
		return
	}
	prev := *rec
	applyProxySwap(rec, req)
	if req.StandbyWeight != nil {
		rec.StandbyWeight = *req.StandbyWeight
	}
	if err := validateRoute(normalizeSlotRecord(rec)); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	if rec.Journal == "" || rec.Protocol < proxyProtocol {
		// Listeners of older releases cannot confirm a generation or
		// decide access policies themselves. The client
		// replaces them through /proxy/start.
		w.Header().Set("X-Station-Proxy", "legacy")
		http.Error(w, "restart legacy proxy before switching", 409)
		return
	}
	timing, err := commitRoute(&prev, rec)
	w.Header().Set("X-Station-Generation", strconv.FormatUint(rec.Generation, 10))
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, errRouteRestored) || timing.Persist == 0 {
			status = http.StatusBadGateway
		}
		daemonLog("proxy %s: switch failed: %v", req.App, err)
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Server-Timing", fmt.Sprintf("persist;dur=%.3f, control;dur=%.3f", us(timing.Persist)/1000, us(timing.Control)/1000))
	w.Header().Set("X-Station-Swap", "applied")
	w.WriteHeader(http.StatusOK)
}

// applyProxySwap mutates rec in-place according to the swap request fields.
func applyProxySwap(rec *SlotRecord, req daemonProxyReq) {
	if s := strings.TrimSpace(req.ActiveUpstream); s != "" {
		rec.ActiveUpstreams = req.ActiveUpstreams
		rec.ActiveUpstream = s
	}
	applyProxyStandby(rec, req)
	if slot := normalizeProxySlot(req.ActiveSlot); slot != "" {
		rec.ActiveSlot = slot
	}
	if slot := normalizeProxySlot(req.StandbySlot); slot != "" && !req.ClearStandby {
		rec.StandbySlot = slot
	}
	if mode := normalizeProxyTrafficMode(req.TrafficMode); mode != "" {
		rec.TrafficMode = mode
	}
	if cookie := strings.TrimSpace(req.CookieName); cookie != "" {
		rec.CookieName = cookie
	}
	if authURL := strings.TrimSpace(req.AuthURL); authURL != "" {
		rec.AuthURL = authURL
	}
	if sessionURL := strings.TrimSpace(req.SessionURL); sessionURL != "" {
		rec.SessionURL = sessionURL
	}
	if sessionToken := strings.TrimSpace(req.SessionToken); sessionToken != "" {
		rec.SessionToken = sessionToken
	}
	// Always taken from the request: an absent policy means relayd decides.
	rec.AccessPolicy = strings.TrimSpace(req.AccessPolicy)
	rec.IPAllowlist, rec.TrustForwarded = req.IPAllowlist, req.TrustForwarded
	applyProxyPublicHost(rec, req)
}

func applyProxyStandby(rec *SlotRecord, req daemonProxyReq) {
	if req.ClearStandby {
		rec.StandbyWeight = 0
		rec.StandbyUpstreams = nil
		rec.StandbyUpstream = ""
		rec.StandbySlot = ""
		return
	}
	if s := strings.TrimSpace(req.StandbyUpstream); s != "" {
		rec.StandbyUpstreams = req.StandbyUpstreams
		rec.StandbyUpstream = s
		rec.StandbySlot = firstProxyValue(normalizeProxySlot(req.StandbySlot), rec.StandbySlot, nextProxySlot(rec.ActiveSlot))
	}
}

func applyProxyPublicHost(rec *SlotRecord, req daemonProxyReq) {
	if req.ClearPublicHost {
		rec.PublicHost = ""
	} else if s := strings.TrimSpace(req.PublicHost); s != "" {
		rec.PublicHost = s
	}
}

func daemonProxyStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, msgNotAllowed, http.StatusMethodNotAllowed)
		return
	}
	var req daemonStopAppReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, msgBadRequest+err.Error(), http.StatusBadRequest)
		return
	}
	if !validProxyApp(req.App) {
		http.Error(w, msgAppRequired, http.StatusBadRequest)
		return
	}
	if err := stopProxyListener(req.App); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// Only report liveness. Container records contain environment secrets.
func daemonContainerRunning(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" || len(id) > 20 || strings.Trim(id, "0123456789abcdef") != "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	rec, err := loadRecord(id)
	if err != nil || rec == nil || rec.ID != id || rec.PID <= 0 || !pidAlive(rec.PID) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if r.URL.Query().Get("probe") == "http" {
		path := r.URL.Query().Get("path")
		strict := path != ""
		if !strict {
			path = "/"
		}
		if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || strings.ContainsAny(path, "?#") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		host := rec.IP
		if host == "" {
			host = "127.0.0.1"
		}
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, "http://"+net.JoinHostPort(host, strconv.Itoa(rec.Port))+path, nil)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		req.Header.Set("User-Agent", "Relay-Readiness/1")
		client := http.Client{Timeout: 1500 * time.Millisecond, Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := client.Do(req)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		resp.Body.Close()
		if strict && resp.StatusCode/100 != 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func daemonContainerWaitReady(w http.ResponseWriter, r *http.Request) {
	var req waitReadyReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, msgBadRequest+err.Error(), http.StatusBadRequest)
		return
	}
	if req.ID == "" || len(req.ID) > 20 || strings.Trim(req.ID, "0123456789abcdef") != "" {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	writeJSON(w, waitReady(r.Context(), req))
}

func daemonContainerStats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, collectStats(r.URL.Query().Get("app")))
}

func daemonStats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"daemon": selfStats(), "containers": collectStats("")})
}

// daemonContainerLogs returns the tail of a container's log.
func daemonContainerLogs(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" || len(id) > 20 || strings.Trim(id, "0123456789abcdef") != "" {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	n, _ := strconv.Atoi(r.URL.Query().Get("tail"))
	if n <= 0 || n > 10000 {
		n = 200
	}
	w.Header().Set(hdrContentType, "text/plain; charset=utf-8")
	if r.URL.Query().Get("follow") == "1" {
		followContainerLog(w, r, id, n)
		return
	}
	_, _ = io.WriteString(w, tailFile(logPath(id), n))
}
