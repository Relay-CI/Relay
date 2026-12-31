// main.go
package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/crypto/argon2"
	_ "modernc.org/sqlite"
)

const relaydServiceUsage = `relayd service — manage systemd unit (Linux)

Usage:
	relayd service unit [--name relayd] [--user root] [--group root] [--data-dir /var/lib/relayd] [--addr :8080] [--bin /usr/local/bin/relayd]
	relayd service install [--name relayd] [--user root] [--group root] [--data-dir /var/lib/relayd] [--addr :8080] [--bin /usr/local/bin/relayd]
	relayd service enable-station [--name relayd]   run an installed service as root, which the Station engine needs

Examples:
	relayd service unit
	sudo relayd service install --user relay --group relay --data-dir /var/lib/relayd
`

const relaydRunUsage = `relayd — Relay agent

Usage:
	relayd [--addr :8080] [--port 8080] [--data-dir ./data] [--socket /path/to/relay.sock] [--no-socket]
	relayd [--cloud-agent] [--cloud-hub]
	relayd version
	relayd service <...>

Examples:
	relayd
	relayd --port 9090
	relayd --addr 0.0.0.0:9090
	relayd --cloud-agent
	relayd --cloud-hub
	relayd --data-dir /var/lib/relayd --socket /var/lib/relayd/relay.sock
`

type relaydRunConfig struct {
	Addr          string
	DataDir       string
	SocketPath    string
	DisableSocket bool
	CloudAgent    bool
	CloudHub      bool
	ShowVersion   bool
}

func parseRelaydRunArgs(args []string) (relaydRunConfig, error) {
	var cfg relaydRunConfig
	for i := 0; i < len(args); i++ {
		a := strings.TrimSpace(args[i])
		switch {
		case a == "version" || a == "--version" || a == "-version":
			cfg.ShowVersion = true
		case a == "--help" || a == "-h" || a == "help":
			return cfg, fmt.Errorf("%s", relaydRunUsage)
		case a == "--no-socket":
			cfg.DisableSocket = true
		case a == "--cloud-agent":
			cfg.CloudAgent = true
		case a == "--cloud-hub":
			cfg.CloudHub = true
		case a == "--addr":
			i++
			if i >= len(args) {
				return cfg, fmt.Errorf("--addr requires a value")
			}
			cfg.Addr = strings.TrimSpace(args[i])
		case strings.HasPrefix(a, "--addr="):
			cfg.Addr = strings.TrimSpace(strings.TrimPrefix(a, "--addr="))
		case a == "--port":
			i++
			if i >= len(args) {
				return cfg, fmt.Errorf("--port requires a value")
			}
			port := strings.TrimSpace(args[i])
			if _, err := strconv.Atoi(port); err != nil {
				return cfg, fmt.Errorf("invalid --port value %q", port)
			}
			cfg.Addr = ":" + port
		case strings.HasPrefix(a, "--port="):
			port := strings.TrimSpace(strings.TrimPrefix(a, "--port="))
			if _, err := strconv.Atoi(port); err != nil {
				return cfg, fmt.Errorf("invalid --port value %q", port)
			}
			cfg.Addr = ":" + port
		case a == "--data-dir":
			i++
			if i >= len(args) {
				return cfg, fmt.Errorf("--data-dir requires a value")
			}
			cfg.DataDir = strings.TrimSpace(args[i])
		case strings.HasPrefix(a, "--data-dir="):
			cfg.DataDir = strings.TrimSpace(strings.TrimPrefix(a, "--data-dir="))
		case a == "--socket":
			i++
			if i >= len(args) {
				return cfg, fmt.Errorf("--socket requires a value")
			}
			cfg.SocketPath = strings.TrimSpace(args[i])
		case strings.HasPrefix(a, "--socket="):
			cfg.SocketPath = strings.TrimSpace(strings.TrimPrefix(a, "--socket="))
		default:
			return cfg, fmt.Errorf("unknown argument %q", a)
		}
	}
	return cfg, nil
}

//go:embed ui/*
var uiFS embed.FS

const dashboardSessionCookie = "relay_session"

var (
	relaydVersion   = "dev"
	relaydCommit    = "unknown"
	relaydBuildDate = "unknown"
)

func relaydVersionLine() string {
	return fmt.Sprintf("relayd %s (commit=%s built=%s os=%s arch=%s)", relaydVersion, relaydCommit, relaydBuildDate, runtime.GOOS, runtime.GOARCH)
}

func stationBinaryVersion() (version string, binaryPath string, err error) {
	bin, err := ensureVesselBinary()
	if err != nil {
		return "", "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--version")
	setCmdHideWindow(cmd)
	out, runErr := runCommandCaptured(cmd)
	if runErr != nil {
		return "", bin, runErr
	}
	return strings.TrimSpace(string(out)), bin, nil
}

// ctxKey is used to attach per-connection metadata injected by ConnContext.
type ctxKey int

const (
	// ctxKeySocket marks requests that arrived over the Unix domain socket.
	// The socket is protected by filesystem permissions (0600), so these
	// connections are considered pre-authenticated and do not need a token.
	ctxKeySocket ctxKey = iota
)

type DeployEnv string

const (
	EnvPreview DeployEnv = "preview"
	EnvProd    DeployEnv = "prod"
	EnvStaging DeployEnv = "staging"
	EnvDev     DeployEnv = "dev"
)

type DeployStatus string

const (
	StatusQueued  DeployStatus = "queued"
	StatusRunning DeployStatus = "running"
	StatusFailed  DeployStatus = "failed"
	StatusSuccess DeployStatus = "success"
)

func isActiveDeployStatus(status DeployStatus) bool {
	switch string(status) {
	case "queued", "running", "building":
		return true
	default:
		return false
	}
}

type DeployRequest struct {
	stationServices []ServiceConfig
	stationVolumes  []string  // lane configuration only, never accepted from JSON
	App             string    `json:"app"`
	RepoURL         string    `json:"repo_url"`
	Branch          string    `json:"branch"`
	CommitSHA       string    `json:"commit_sha"`
	Env             DeployEnv `json:"env"`
	WorkspaceEnv    DeployEnv `json:"workspace_env,omitempty"`
	WorkspaceBranch string    `json:"workspace_branch,omitempty"`

	// Optional overrides; otherwise resolved from detected plan / relay.config.json
	InstallCmd string `json:"install_cmd"`
	BuildCmd   string `json:"build_cmd"`
	StartCmd   string `json:"start_cmd"`

	ServicePort   int    `json:"service_port"`
	ReadinessPath string `json:"-"`
	HostPort      int    `json:"host_port"`
	// Internal marker so persisted explicit preview ports are not silently re-assigned.
	HostPortExplicit bool     `json:"-"`
	PublicHost       string   `json:"public_host"`
	PublicHosts      []string `json:"public_hosts,omitempty"`

	Mode        string `json:"mode"`         // "traefik" or "port"
	TrafficMode string `json:"traffic_mode"` // "edge" or "session"
	Source      string `json:"source"`       // "git" or "sync"
	Engine      string `json:"engine"`       // "docker" or "station"/"vessel"; overrides stored app state when set
	ForceDrain  bool   `json:"force_drain"`  // kill draining standby slot immediately instead of waiting
	// SwitchMode lets a deploy move a running lane between HTTP and a direct
	// TCP/UDP/worker mode: Relay stops the app containers and clears HTTP
	// hostnames instead of rejecting the deploy.
	SwitchMode        bool `json:"switch_mode,omitempty"`
	RequireCompanions bool `json:"require_companions,omitempty"`
	// DirectProxy carries relay.config.json's zero_downtime settings into the
	// rollout. Nil means "use the lane's saved settings" (start, restart).
	DirectProxy *directProxySettings `json:"-"`

	// Variant deploys a production experiment next to the lane's control
	// instead of replacing it (see variants.go). VariantWeight is the percent
	// of new visitors it receives; nil keeps the variant's current weight.
	Variant            string   `json:"variant,omitempty"`
	VariantWeight      *float64 `json:"variant_weight,omitempty"`
	VariantDescription string   `json:"variant_description,omitempty"`
	// Replicas, when > 0, sets the lane's container count before this deploy.
	Replicas int `json:"replicas,omitempty"`

	CommitMessage string `json:"commit_message,omitempty"`
	DeployedBy    string `json:"-"` // username of the user who triggered the deploy
	GitToken      string `json:"-"` // injected at clone time, never serialized
}

type Deploy struct {
	ID            string       `json:"id"`
	App           string       `json:"app"`
	RepoURL       string       `json:"repo_url"`
	Branch        string       `json:"branch"`
	CommitSHA     string       `json:"commit_sha"`
	Env           DeployEnv    `json:"env"`
	Status        DeployStatus `json:"status"`
	CreatedAt     time.Time    `json:"created_at"`
	StartedAt     *time.Time   `json:"started_at,omitempty"`
	EndedAt       *time.Time   `json:"ended_at,omitempty"`
	Error         string       `json:"error,omitempty"`
	LogPath       string       `json:"log_path"`
	ImageTag      string       `json:"image_tag,omitempty"`
	PrevImage     string       `json:"previous_image_tag,omitempty"`
	PreviewURL    string       `json:"preview_url,omitempty"`
	Source        string       `json:"source,omitempty"`
	BuildNumber   int          `json:"build_number,omitempty"`
	DeployedBy    string       `json:"deployed_by,omitempty"`
	CommitMessage string       `json:"commit_message,omitempty"`
}

type DeployJob struct {
	ID            string
	Req           DeployRequest
	Rollback      bool
	RollbackImage string
	PromoteImage  string
	// PreserveHistory redeploys RollbackImage without making the outgoing
	// image the new rollback target — used when re-rolling the same build
	// (e.g. to apply a replica count), where "previous" must not change.
	PreserveHistory bool
}

type AppSecret struct {
	App    string `json:"app"`
	Env    string `json:"env"`
	Branch string `json:"branch"`
	Key    string `json:"key"`
	Value  string `json:"value"`
}

type SyncStartRequest struct {
	App          string    `json:"app"`
	Branch       string    `json:"branch"`
	Env          DeployEnv `json:"env"`
	BaseVersion  string    `json:"base_version,omitempty"`
	LocalChanged bool      `json:"local_changed,omitempty"`
}

type SyncStartResponse struct {
	SessionID        string `json:"session_id"`
	WorkspaceVersion string `json:"workspace_version,omitempty"`
}

type ManifestFile struct {
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	Mtime    int64  `json:"mtime"`
	Sha256   string `json:"sha256,omitempty"`
	Hash     string `json:"hash,omitempty"`
	HashAlgo string `json:"hash_algo,omitempty"`
}

type SyncPlanRequest struct {
	Files []ManifestFile `json:"files"`
}

type SyncPlanResponse struct {
	Need   []string `json:"need"`
	Delete []string `json:"delete"`
}

type SyncDeleteRequest struct {
	Paths []string `json:"paths"`
}

type SyncSession struct {
	ID            string
	App           string
	Branch        string
	Env           DeployEnv
	RepoDir       string
	StagingDir    string
	CreatedAt     time.Time
	DeleteList    []string
	UploadedBytes int64
	MaxBytes      int64
	Manifest      map[string]ManifestFile
	uploadMu      sync.Mutex
}

// ─── User auth ───────────────────────────────────────────────────────────────

type User struct {
	ID           string
	Username     string
	PasswordHash string
	Role         string // "owner", "admin", "deployer", "viewer"
}

type UserPermission struct {
	UserID string `json:"-"`
	App    string `json:"app"`
	Env    string `json:"env"`
	Role   string `json:"role"`
}

type UserSession struct {
	Token    string
	UserID   string
	Username string
	Role     string
}

type AuthCode struct {
	Code     string
	UserID   string
	Username string
	Role     string
}

// ─── Container runtime abstraction ───────────────────────────────────────────

type Server struct {
	mu      sync.RWMutex
	deploys map[string]*Deploy

	queue chan DeployJob

	syncMu       sync.Mutex
	syncSessions map[string]*SyncSession

	dataDir               string
	workspacesDir         string
	logsDir               string
	pluginsDir            string
	acmeWebroot           string
	caddyLogsDir          string
	httpAddr              string
	edgeTokenMu           sync.Mutex
	edgeTokens            [128]atomic.Pointer[laneToken]
	edgeTokenKey          []byte
	edgePresenceMu        sync.Mutex
	edgePresenceReady     bool
	edgePresence          edgePresenceStore
	edgeRoutes            sync.Map // lane -> *edgeRoute
	edgeRouteGeneration   atomic.Uint64
	edgeSlotUpstreams     sync.Map // edgeSlotEndpointKey -> edgeSlotEndpoint
	corsOrigins           map[string]struct{}
	allowAllCORS          bool
	corsMu                sync.RWMutex
	enablePluginMutations bool
	pluginMutationsMu     sync.RWMutex

	db          *sql.DB
	analyticsDB *sql.DB
	relayDB     *relayDBManager

	apiToken        string
	secretKeyMu     sync.RWMutex
	secretKey       []byte // 32-byte AES-256 key for encrypting secrets at rest; nil = secrets cannot be saved
	secretKeySource string

	buildpacks []Buildpack

	databaseJobs sync.Map // key: database container → bool; one backup or restore at a time

	building sync.Map // key: "app__env__branch" → bool; guards per-lane build dedup

	// Drain timers outlive the deploy that created them, so route changes must
	// be serialized per lane and stale timers must never race a newer switch.
	edgeProxyLocks sync.Map // key: "app__env__branch" → *sync.Mutex
	authSetupMu    sync.Mutex

	portMu        sync.Mutex
	reservedPorts map[int]string // host port → lane container name, until its deploy ends

	buildCancelsMu sync.Mutex
	buildCancels   map[string]context.CancelFunc // deployID → active cancel func

	webhookRateMu    sync.Mutex
	webhookHits      map[string][]time.Time // repoURL → recent trigger timestamps
	loginRateMu      sync.Mutex
	loginHitsByIP    map[string][]time.Time // client IP → recent failed-login timestamps
	loginHitsByUser  map[string][]time.Time // lowercased username → recent failed-login timestamps
	githubAPIURL     string
	githubHTTPClient *http.Client
	githubTokenMu    sync.Mutex
	githubTokens     map[string]githubCachedInstallationToken
	githubCheckMu    sync.Mutex
	githubStatusWG   sync.WaitGroup

	rolloutWatchMu sync.Mutex
	rolloutWatches map[string]struct{}

	eventsMu    sync.RWMutex
	eventsChans map[chan []byte]struct{}

	runtime        ContainerRuntime
	stationRuntime ContainerRuntime
	globalProxyMu  sync.Mutex

	acmeMu       sync.Mutex
	acmeServer   *http.Server
	acmeListener net.Listener
	socketPath   string
	cloud        *cloudController
}

// ---------------------- Preview URL helper ----------------------

// serverConfigGet reads a single key from the server_config table.
// Returns "" if the key doesn't exist or on any error.
func (s *Server) serverConfigGet(key string) string {
	var val string
	_ = s.db.QueryRow(`SELECT value FROM server_config WHERE key=?`, key).Scan(&val)
	return strings.TrimSpace(val)
}

func deriveRelaySecretKey(raw string) []byte {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	h := sha256.Sum256([]byte(raw))
	key := make([]byte, sha256.Size)
	copy(key, h[:])
	return key
}

func (s *Server) relaySecretKey() []byte {
	s.secretKeyMu.RLock()
	defer s.secretKeyMu.RUnlock()
	if len(s.secretKey) != sha256.Size {
		return nil
	}
	key := make([]byte, sha256.Size)
	copy(key, s.secretKey)
	return key
}

func (s *Server) relaySecretKeyConfigured() bool {
	return len(s.relaySecretKey()) == sha256.Size
}

func (s *Server) relaySecretKeySource() string {
	s.secretKeyMu.RLock()
	defer s.secretKeyMu.RUnlock()
	return s.secretKeySource
}

func (s *Server) setRelaySecretKey(raw string, source string) {
	s.secretKeyMu.Lock()
	defer s.secretKeyMu.Unlock()
	s.secretKey = deriveRelaySecretKey(raw)
	if len(s.secretKey) == sha256.Size {
		s.secretKeySource = source
	} else {
		s.secretKeySource = ""
	}
}

// serverBaseDomain returns the effective base domain: DB value first, then env var.
func (s *Server) serverBaseDomain() string {
	if base := s.serverConfigGet("base_domain"); base != "" {
		return base
	}
	return strings.TrimSpace(os.Getenv("RELAY_BASE_DOMAIN"))
}

func (s *Server) serverDashboardHost() string {
	if host := s.serverConfigGet("dashboard_host"); host != "" {
		return host
	}
	return strings.TrimSpace(os.Getenv("RELAY_DASHBOARD_HOST"))
}

func listenAddrPort(addr string) int {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return 0
	}
	_, port, err := net.SplitHostPort(addr)
	if err == nil {
		p, _ := strconv.Atoi(port)
		return p
	}
	if strings.HasPrefix(addr, ":") {
		p, _ := strconv.Atoi(strings.TrimPrefix(addr, ":"))
		return p
	}
	return 0
}

// autoPreviewHostFull resolves the effective managed hostname for the given lane.
func (s *Server) autoPreviewHostFull(env DeployEnv, app, branch, existingHost string) string {
	return s.managedLaneHost(env, app, branch, existingHost)
}

// acmeDisabled returns true when the operator has disabled the lightweight
// ACME HTTP-01 listener via admin settings or RELAY_DISABLE_ACME=true.
func (s *Server) acmeDisabled() bool {
	if v := strings.TrimSpace(os.Getenv("RELAY_DISABLE_ACME")); v == "true" || v == "1" {
		return true
	}
	return s.serverConfigGet("acme_disabled") == "true"
}

type customHostRule struct {
	ID                  string `json:"id,omitempty"`
	Host                string `json:"host"`
	Action              string `json:"action"`
	RedirectURL         string `json:"redirect_url,omitempty"`
	RedirectCode        int    `json:"redirect_code,omitempty"`
	PreservePath        bool   `json:"preserve_path,omitempty"`
	UpstreamURL         string `json:"upstream_url,omitempty"`
	ResponseStatus      int    `json:"response_status,omitempty"`
	ResponseBody        string `json:"response_body,omitempty"`
	ResponseContentType string `json:"response_content_type,omitempty"`
}

func normalizeCustomHostRules(rules []customHostRule) []customHostRule {
	out := make([]customHostRule, 0, len(rules))
	for _, rule := range rules {
		rule.ID = strings.TrimSpace(rule.ID)
		rule.Host = normalizedHostname(rule.Host)
		rule.Action = strings.TrimSpace(rule.Action)
		rule.RedirectURL = strings.TrimSpace(rule.RedirectURL)
		rule.UpstreamURL = strings.TrimSpace(rule.UpstreamURL)
		rule.ResponseContentType = strings.TrimSpace(rule.ResponseContentType)
		if rule.RedirectCode == 0 {
			rule.RedirectCode = http.StatusFound
		}
		if rule.ResponseStatus == 0 {
			rule.ResponseStatus = http.StatusOK
		}
		out = append(out, rule)
	}
	return out
}

func validateAbsoluteHTTPURL(raw string, field string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("%s must be a valid URL", field)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("%s must use http or https", field)
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return fmt.Errorf("%s must include a host", field)
	}
	return nil
}

func validateCustomHostRule(rule customHostRule, relayPort int) error {
	if err := validateProxyHostname(rule.Host, "custom_host_rules.host"); err != nil {
		return err
	}
	switch rule.Action {
	case "redirect":
		if err := validateAbsoluteHTTPURL(rule.RedirectURL, "custom_host_rules.redirect_url"); err != nil {
			return err
		}
		switch rule.RedirectCode {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		default:
			return fmt.Errorf("custom_host_rules.redirect_code must be 301, 302, 307, or 308")
		}
	case "reverse_proxy":
		if err := validateAbsoluteHTTPURL(rule.UpstreamURL, "custom_host_rules.upstream_url"); err != nil {
			return err
		}
	case "static_response":
		if rule.ResponseStatus < 100 || rule.ResponseStatus > 599 {
			return fmt.Errorf("custom_host_rules.response_status must be between 100 and 599")
		}
	case "relay_dashboard":
		if relayPort <= 0 {
			return fmt.Errorf("relay dashboard host rules require Relay to listen on a TCP port")
		}
	default:
		return fmt.Errorf("custom_host_rules.action must be redirect, reverse_proxy, static_response, or relay_dashboard")
	}
	return nil
}

func encodeCustomHostRules(rules []customHostRule) string {
	rules = normalizeCustomHostRules(rules)
	if len(rules) == 0 {
		return ""
	}
	data, err := json.Marshal(rules)
	if err != nil {
		return ""
	}
	return string(data)
}

func parseCustomHostRules(raw string) []customHostRule {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var rules []customHostRule
	if err := json.Unmarshal([]byte(raw), &rules); err != nil {
		return nil
	}
	return normalizeCustomHostRules(rules)
}

func (s *Server) serverCustomHostRules() []customHostRule {
	return parseCustomHostRules(s.serverConfigGet("custom_host_rules"))
}

type doctorCheck struct {
	Status  string `json:"status"`
	Summary string `json:"summary"`
	Detail  string `json:"detail,omitempty"`
	Hint    string `json:"hint,omitempty"`
}

type appDoctorLane struct {
	App        string   `json:"app"`
	Env        string   `json:"env"`
	Branch     string   `json:"branch"`
	Health     string   `json:"health"` // "ok", "warn", "error", "stopped"
	ActiveSlot string   `json:"active_slot,omitempty"`
	EdgeStatus string   `json:"edge_status"` // "running", "stopped", "missing"
	SlotStatus string   `json:"slot_status,omitempty"`
	OOMKilled  bool     `json:"oom_killed,omitempty"`
	ExitCode   int      `json:"exit_code,omitempty"`
	Issues     []string `json:"issues,omitempty"`
	Hints      []string `json:"hints,omitempty"`
}

type doctorReport struct {
	GeneratedAt       int64                  `json:"generated_at"`
	HTTPAddr          string                 `json:"http_addr"`
	SocketPath        string                 `json:"socket_path,omitempty"`
	BaseDomain        string                 `json:"base_domain,omitempty"`
	DashboardHost     string                 `json:"dashboard_host,omitempty"`
	ManagedExampleURL string                 `json:"managed_example_url,omitempty"`
	WebhookURL        string                 `json:"webhook_url,omitempty"`
	Checks            map[string]doctorCheck `json:"checks"`
	Apps              []appDoctorLane        `json:"apps,omitempty"`
}

func doctorOK(summary string, detail ...string) doctorCheck {
	check := doctorCheck{Status: "ok", Summary: summary}
	if len(detail) > 0 {
		check.Detail = detail[0]
	}
	return check
}

func doctorWarn(summary string, detail string, hint string) doctorCheck {
	return doctorCheck{Status: "warn", Summary: summary, Detail: detail, Hint: hint}
}

func doctorError(summary string, detail string, hint string) doctorCheck {
	return doctorCheck{Status: "error", Summary: summary, Detail: detail, Hint: hint}
}

func doctorInfo(summary string, detail string) doctorCheck {
	return doctorCheck{Status: "info", Summary: summary, Detail: detail}
}

func ensureDirWritable(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return errors.New("directory path is empty")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	probe := filepath.Join(dir, ".relay-doctor-write-test")
	if err := os.WriteFile(probe, []byte("ok"), 0o600); err != nil {
		return err
	}
	_ = os.Remove(probe)
	return nil
}

func dockerServerVersion() (string, error) {
	out, err := exec.Command("docker", "version", "--format", "{{.Server.Version}}").CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return "", errors.New(msg)
	}
	version := strings.TrimSpace(string(out))
	if version == "" {
		return "", errors.New("docker returned an empty server version")
	}
	return version, nil
}

func resolveHostIPs(host string) ([]string, error) {
	if strings.TrimSpace(host) == "" {
		return nil, errors.New("host is empty")
	}
	ips, err := net.LookupHost(host)
	if err != nil {
		return nil, err
	}
	filtered := make([]string, 0, len(ips))
	for _, ip := range ips {
		if strings.TrimSpace(ip) != "" {
			filtered = append(filtered, ip)
		}
	}
	if len(filtered) == 0 {
		return nil, errors.New("host resolved without IP records")
	}
	return filtered, nil
}

func httpsReachable(host string) error {
	if strings.TrimSpace(host) == "" {
		return errors.New("host is empty")
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("https://" + host + "/health")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("HTTPS /health returned %d", resp.StatusCode)
	}
	return nil
}

func webhookProbeURL(httpAddr string, dashboardHost string) string {
	if host := strings.TrimSpace(dashboardHost); host != "" {
		return "https://" + host + "/api/webhooks/github"
	}
	port := listenAddrPort(httpAddr)
	if port == 0 || port == 80 {
		return "http://127.0.0.1/api/webhooks/github"
	}
	return fmt.Sprintf("http://127.0.0.1:%d/api/webhooks/github", port)
}

func (s *Server) buildDoctorReport() doctorReport {
	baseDomain := s.serverBaseDomain()
	dashboardHost := s.serverDashboardHost()
	managedExampleURL := ""
	if baseDomain != "" {
		managedExampleURL = "https://" + fmt.Sprintf("relay-doctor-main.%s", baseDomain)
	}
	report := doctorReport{
		GeneratedAt:       time.Now().UnixMilli(),
		HTTPAddr:          s.httpAddr,
		SocketPath:        s.socketPath,
		BaseDomain:        baseDomain,
		DashboardHost:     dashboardHost,
		ManagedExampleURL: managedExampleURL,
		WebhookURL:        webhookProbeURL(s.httpAddr, dashboardHost),
		Checks:            map[string]doctorCheck{},
	}

	if err := ensureDirWritable(s.dataDir); err != nil {
		report.Checks["data_dir"] = doctorError("Data directory is not writable", err.Error(), "Check ownership, permissions, and the configured RELAY_DATA_DIR path.")
	} else {
		report.Checks["data_dir"] = doctorOK("Data directory is writable", s.dataDir)
	}

	report.Checks["secret_key"] = s.secretKeyCheck()
	if check, ok := s.backupCheck(); ok {
		report.Checks["backups"] = check
	}

	if version, err := dockerServerVersion(); err != nil {
		report.Checks["docker"] = doctorError("Docker is unavailable", err.Error(), "Install Docker, start the daemon, and confirm the relayd user can talk to it.")
	} else {
		report.Checks["docker"] = doctorOK("Docker daemon is reachable", "server version "+version)
	}

	if s.socketPath == "" {
		report.Checks["socket"] = doctorInfo("Unix socket is disabled", "Set RELAY_SOCKET or omit --no-socket to enable the local CLI transport.")
	} else if fi, err := os.Stat(s.socketPath); err != nil {
		report.Checks["socket"] = doctorWarn("Unix socket path is configured but not present", err.Error(), "Restart relayd or check RELAY_SOCKET.")
	} else {
		report.Checks["socket"] = doctorOK("Unix socket is present", fi.Mode().String())
	}

	if s.acmeDisabled() {
		report.Checks["acme"] = doctorWarn("ACME helper listener is disabled", "Relay will not bind port 80 for HTTP-01 challenges.", "Leave it disabled only if another ACME/TLS layer already owns port 80.")
	} else if s.acmeListener == nil {
		report.Checks["acme"] = doctorWarn("ACME helper listener is not active", "Relay could not confirm a live port 80 listener.", "Ensure port 80 is open or let the Caddy proxy handle HTTP-01 challenges.")
	} else {
		report.Checks["acme"] = doctorOK("ACME helper listener is active", s.acmeListener.Addr().String())
	}

	if baseDomain == "" {
		report.Checks["base_domain"] = doctorInfo("Managed base domain is not configured", "Set Base Domain if you want Relay to auto-assign app subdomains.")
	} else {
		testHost := "relay-doctor-main." + baseDomain
		if ips, err := resolveHostIPs(testHost); err != nil {
			report.Checks["base_domain"] = doctorWarn("Wildcard DNS could not be verified", err.Error(), "Point *.your-domain at this server before relying on managed subdomains.")
		} else {
			report.Checks["base_domain"] = doctorOK("Wildcard-style DNS resolves", strings.Join(ips, ", "))
		}
	}

	if dashboardHost == "" {
		report.Checks["dashboard_host"] = doctorInfo("Dashboard host is not configured", "Set Dashboard Host if you want Relay itself behind managed HTTPS.")
	} else {
		if ips, err := resolveHostIPs(dashboardHost); err != nil {
			report.Checks["dashboard_host"] = doctorWarn("Dashboard host does not resolve yet", err.Error(), "Create an A or CNAME record for the dashboard host.")
		} else if err := httpsReachable(dashboardHost); err != nil {
			check := doctorWarn("Dashboard DNS resolves but HTTPS is not healthy yet", err.Error(), "Wait for Caddy to issue a certificate or check ports 80/443 and public routing.")
			check.Detail += " | " + strings.Join(ips, ", ")
			report.Checks["dashboard_host"] = check
		} else {
			report.Checks["dashboard_host"] = doctorOK("Dashboard host resolves and HTTPS is reachable", strings.Join(ips, ", "))
		}
	}

	if baseDomain == "" && dashboardHost == "" {
		report.Checks["caddy_proxy"] = doctorInfo("Global proxy is optional right now", "Set a base domain or dashboard host to make Relay manage HTTPS routes.")
	} else if s.runtime.IsRunning("relay-global-proxy") {
		report.Checks["caddy_proxy"] = doctorOK("Global Caddy proxy is running", "relay-global-proxy")
	} else {
		report.Checks["caddy_proxy"] = doctorWarn("Global Caddy proxy is not running", "Relay could not find the relay-global-proxy container.", "Check Docker health and re-save the server domain settings.")
	}

	report.Checks["webhook"] = doctorInfo("GitHub webhook endpoint", report.WebhookURL)

	// Memory and swap
	totalMB := hostTotalMemMB()
	swapMB := hostSwapTotalMB()
	availMB := hostAvailableMemMB()
	if totalMB > 0 {
		if swapMB == 0 && totalMB <= 4096 {
			report.Checks["memory"] = doctorWarn(
				fmt.Sprintf("No swap configured (%d MB RAM)", totalMB),
				"Build memory spikes can OOM-kill production containers.",
				"sudo fallocate -l 2G /swapfile && sudo mkswap /swapfile && sudo swapon /swapfile",
			)
		} else if availMB > 0 && availMB < 256 {
			report.Checks["memory"] = doctorWarn(
				fmt.Sprintf("Low available memory: %d MB free", availMB),
				fmt.Sprintf("Total %d MB, swap %d MB. Builds may OOM-kill production containers.", totalMB, swapMB),
				"Upgrade server RAM or reduce concurrent build workers.",
			)
		} else {
			detail := fmt.Sprintf("%d MB RAM", totalMB)
			if swapMB > 0 {
				detail += fmt.Sprintf(", %d MB swap", swapMB)
			}
			if availMB > 0 {
				detail += fmt.Sprintf(", %d MB available", availMB)
			}
			report.Checks["memory"] = doctorOK("Memory", detail)
		}
	}

	// Disk usage
	if total, avail := diskInfo(s.dataDir); total > 0 {
		usedPct := 100 - int(float64(avail)/float64(total)*100)
		detail := fmt.Sprintf("%d%% used (%d MB free of %d MB)", usedPct, avail, total)
		switch {
		case usedPct >= 90:
			report.Checks["disk"] = doctorError("Disk critically full", detail,
				"Free space now: docker system prune -f")
		case usedPct >= 80:
			report.Checks["disk"] = doctorWarn("Disk usage high", detail,
				"Run: docker system prune -f to reclaim build cache.")
		default:
			report.Checks["disk"] = doctorOK("Disk", detail)
		}
	}

	// Per-app lane health
	appRows, appErr := s.db.Query(
		`SELECT app, env, branch, COALESCE(active_slot,''), COALESCE(stopped,0), COALESCE(mode,''), COALESCE(engine,'')
		 FROM app_state ORDER BY app, env, branch`,
	)
	if appErr == nil {
		defer appRows.Close()
		for appRows.Next() {
			var lane appDoctorLane
			var serviceMode, engine string
			var stopped int
			if err := appRows.Scan(&lane.App, &lane.Env, &lane.Branch, &lane.ActiveSlot, &stopped, &serviceMode, &engine); err != nil {
				continue
			}
			if stopped != 0 {
				lane.Health = "stopped"
				lane.EdgeStatus = "stopped"
				report.Apps = append(report.Apps, lane)
				continue
			}

			runtime := s.runtimeForEngine(engine)
			edgeName := appBaseContainerName(lane.App, DeployEnv(lane.Env), lane.Branch)
			if directMode(serviceMode) {
				lane.EdgeStatus = "not applicable"
			} else if runtime.IsRunning(edgeName) {
				lane.EdgeStatus = "running"
			} else if runtime.ContainerExists(edgeName) {
				lane.EdgeStatus = "stopped"
				lane.Issues = append(lane.Issues, "Edge router container is not running")
			} else {
				lane.EdgeStatus = "missing"
				lane.Issues = append(lane.Issues, "Edge router container is missing")
			}

			if lane.ActiveSlot != "" {
				slotName := appSlotContainerName(lane.App, DeployEnv(lane.Env), lane.Branch, lane.ActiveSlot)
				if runtime.IsRunning(slotName) {
					lane.SlotStatus = "running"
				} else if runtime.ContainerExists(slotName) {
					if cst := s.laneContainerState(engine, slotName); cst != nil {
						lane.SlotStatus = cst.Status
						lane.OOMKilled = cst.OOMKilled
						lane.ExitCode = cst.ExitCode
					} else {
						lane.SlotStatus = "exited"
					}
					msg := fmt.Sprintf("Active slot %s not running (status: %s)", lane.ActiveSlot, lane.SlotStatus)
					if lane.OOMKilled {
						msg += " — OOMKilled"
						lane.Hints = append(lane.Hints, "Enable swap or increase RAM to prevent OOM kills.")
					}
					lane.Issues = append(lane.Issues, msg)
					lane.Hints = append(lane.Hints, fmt.Sprintf("relay restart %s --env %s", lane.App, lane.Env))
				} else {
					lane.SlotStatus = "missing"
					lane.Issues = append(lane.Issues, fmt.Sprintf("Active slot container %s is missing", lane.ActiveSlot))
				}
			}

			switch {
			case len(lane.Issues) == 0:
				lane.Health = "ok"
			case lane.SlotStatus == "missing" || lane.EdgeStatus == "missing":
				lane.Health = "error"
			default:
				lane.Health = "warn"
			}

			report.Apps = append(report.Apps, lane)
		}
	}

	return report
}

func (s *Server) handleDoctor(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, 405, "method not allowed")
		return
	}
	writeJSON(w, 200, s.buildDoctorReport())
}

// handleStatus returns a server-wide table of all app lanes with their current
// runtime state: active slot, container status, OOM info, and overall health.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, 405, "method not allowed")
		return
	}

	type slotInfo struct {
		Slot      string `json:"slot"`
		Container string `json:"container"`
		Running   bool   `json:"running"`
		Status    string `json:"status,omitempty"`
		OOMKilled bool   `json:"oom_killed,omitempty"`
		ExitCode  int    `json:"exit_code,omitempty"`
	}

	type appEntry struct {
		App         string    `json:"app"`
		Env         string    `json:"env"`
		Branch      string    `json:"branch"`
		Stopped     bool      `json:"stopped,omitempty"`
		ActiveSlot  string    `json:"active_slot,omitempty"`
		EdgeRunning bool      `json:"edge_running"`
		ActiveState *slotInfo `json:"active_state,omitempty"`
		Health      string    `json:"health"` // "healthy", "degraded", "down", "stopped"
	}

	rows, err := s.db.Query(
		`SELECT app, env, branch, COALESCE(active_slot,''), COALESCE(stopped,0), COALESCE(mode,''), COALESCE(engine,'')
		 FROM app_state ORDER BY app, env, branch`,
	)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	defer rows.Close()

	var entries []appEntry
	for rows.Next() {
		var e appEntry
		var serviceMode, engine string
		var stopped int
		if err := rows.Scan(&e.App, &e.Env, &e.Branch, &e.ActiveSlot, &stopped, &serviceMode, &engine); err != nil {
			continue
		}
		e.Stopped = stopped != 0

		runtime := s.runtimeForEngine(engine)
		edgeName := appBaseContainerName(e.App, DeployEnv(e.Env), e.Branch)
		e.EdgeRunning = runtime.IsRunning(edgeName)

		if e.ActiveSlot != "" {
			slotName := appSlotContainerName(e.App, DeployEnv(e.Env), e.Branch, e.ActiveSlot)
			si := &slotInfo{
				Slot:      e.ActiveSlot,
				Container: slotName,
				Running:   runtime.IsRunning(slotName),
			}
			if cst := s.laneContainerState(engine, slotName); cst != nil {
				si.Status = cst.Status
				si.OOMKilled = cst.OOMKilled
				si.ExitCode = cst.ExitCode
			}
			e.ActiveState = si
		}

		switch {
		case e.Stopped:
			e.Health = "stopped"
		case e.ActiveSlot == "":
			e.Health = "down"
		case e.ActiveState != nil && e.ActiveState.Running && (directMode(serviceMode) || e.EdgeRunning):
			e.Health = "healthy"
		case e.ActiveState != nil && (e.ActiveState.Running || e.EdgeRunning):
			e.Health = "degraded"
		default:
			e.Health = "down"
		}

		entries = append(entries, e)
	}

	writeJSON(w, 200, map[string]any{
		"generated_at": time.Now().UnixMilli(),
		"apps":         entries,
	})
}

// removeSlotContainerIfNotActive removes a slot container only when it is not
// the currently active slot, preventing accidental cleanup from causing 502s.
func (s *Server) removeSlotContainerIfNotActive(app string, env DeployEnv, branch string, slot string) {
	if st, err := s.getAppState(app, env, branch); err == nil && st != nil {
		if normalizeActiveSlot(st.ActiveSlot) == normalizeActiveSlot(slot) {
			return
		}
	}
	s.removeSlotContainers(s.runtime, app, env, branch, slot)
}

// handleServerConfig handles GET/POST /api/server/config.
func (s *Server) handleServerConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, 200, map[string]any{
			"base_domain":                     s.serverBaseDomain(),
			"dashboard_host":                  s.serverDashboardHost(),
			"acme_disabled":                   s.serverConfigGet("acme_disabled"),
			"custom_host_rules":               s.serverCustomHostRules(),
			"theme_name":                      s.serverConfigGet("theme_name"),
			"theme_css":                       s.serverConfigGet("theme_css"),
			"plugin_mutations_enabled":        s.pluginMutationsEnabled(),
			"relay_secret_key_configured":     s.relaySecretKeyConfigured(),
			"relay_secret_key_source":         s.relaySecretKeySource(),
			"doctor":                          s.buildDoctorReport(),
			"image_retention_per_lane":        s.imageRetentionPerLaneSetting(),
			"unused_image_max_age_days":       s.unusedImageMaxAgeDaysSetting(),
			"log_retention_days":              s.logRetentionDaysSetting(),
			"build_cache_keep_gb":             s.buildCacheKeepGBSetting(),
			"app_read_only_rootfs":            s.appReadOnlyRootFS(),
			"app_run_as":                      s.appRunAs(),
			"cors_origins":                    s.corsOriginsRaw(),
			"rollout_ready_timeout_seconds":   s.rolloutReadyTimeoutSecs(),
			"rollout_drain_seconds":           s.rolloutDrainSecs(),
			"max_upload_bytes":                s.maxUploadBytes(),
			"acme_email":                      s.acmeEmailSetting(),
			"cloudflare_api_token_configured": s.cloudflareAPITokenSetting() != "",
			"max_concurrent_builds":           s.maxConcurrentBuildsRaw(),
		})
	case http.MethodPost:
		var body struct {
			BaseDomain                 *string           `json:"base_domain"`
			DashboardHost              *string           `json:"dashboard_host"`
			ACMEDisabled               *string           `json:"acme_disabled"`
			CustomHostRules            *[]customHostRule `json:"custom_host_rules"`
			ThemeName                  *string           `json:"theme_name"`
			ThemeCSS                   *string           `json:"theme_css"`
			RelaySecretKey             *string           `json:"relay_secret_key"`
			ImageRetentionPerLane      *int              `json:"image_retention_per_lane"`
			UnusedImageMaxAgeDays      *int              `json:"unused_image_max_age_days"`
			LogRetentionDays           *int              `json:"log_retention_days"`
			BuildCacheKeepGB           *int              `json:"build_cache_keep_gb"`
			AppReadOnlyRootFS          *bool             `json:"app_read_only_rootfs"`
			AppRunAs                   *string           `json:"app_run_as"`
			CORSOrigins                *string           `json:"cors_origins"`
			RolloutReadyTimeoutSeconds *int              `json:"rollout_ready_timeout_seconds"`
			RolloutDrainSeconds        *int              `json:"rollout_drain_seconds"`
			MaxUploadBytes             *int64            `json:"max_upload_bytes"`
			ACMEEmail                  *string           `json:"acme_email"`
			CloudflareAPIToken         *string           `json:"cloudflare_api_token"`
			MaxConcurrentBuilds        *string           `json:"max_concurrent_builds"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			httpError(w, 400, "invalid JSON")
			return
		}
		// Only validate and update fields that were actually sent in the request.
		updates := map[string]string{}
		proxyChanged := false
		if body.BaseDomain != nil {
			v := strings.TrimSpace(*body.BaseDomain)
			if err := validateProxyHostname(v, "base_domain"); err != nil {
				httpError(w, 400, err.Error())
				return
			}
			updates["base_domain"] = v
			proxyChanged = true
		}
		if body.DashboardHost != nil {
			v := strings.TrimSpace(*body.DashboardHost)
			if err := validateProxyHostname(v, "dashboard_host"); err != nil {
				httpError(w, 400, err.Error())
				return
			}
			updates["dashboard_host"] = v
			proxyChanged = true
		}
		if body.ACMEDisabled != nil {
			v := ""
			if *body.ACMEDisabled == "true" {
				v = "true"
			}
			updates["acme_disabled"] = v
			proxyChanged = true
		}
		if body.CustomHostRules != nil {
			rules := normalizeCustomHostRules(*body.CustomHostRules)
			relayPort := listenAddrPort(s.httpAddr)
			for _, rule := range rules {
				if err := validateCustomHostRule(rule, relayPort); err != nil {
					httpError(w, 400, err.Error())
					return
				}
			}
			updates["custom_host_rules"] = encodeCustomHostRules(rules)
			proxyChanged = true
		}
		if body.ThemeName != nil {
			updates["theme_name"] = strings.TrimSpace(*body.ThemeName)
		}
		if body.ThemeCSS != nil {
			updates["theme_css"] = *body.ThemeCSS
		}
		var newRelaySecretKey string
		if body.RelaySecretKey != nil {
			newRelaySecretKey = strings.TrimSpace(*body.RelaySecretKey)
			if newRelaySecretKey == "" {
				httpError(w, 400, "relay_secret_key cannot be empty")
				return
			}
			currentKey := s.relaySecretKey()
			nextKey := deriveRelaySecretKey(newRelaySecretKey)
			envSecretKeyActive := strings.TrimSpace(os.Getenv("RELAY_SECRET_KEY")) != ""
			if envSecretKeyActive && len(currentKey) == sha256.Size && !bytes.Equal(currentKey, nextKey) {
				httpError(w, http.StatusConflict, "RELAY_SECRET_KEY is set in the process environment; update the environment value and restart relayd to rotate it")
				return
			}
			if len(currentKey) == sha256.Size && !bytes.Equal(currentKey, nextKey) {
				hasEncryptedRows, err := hasEncryptedSecretRows(s.db)
				if err != nil {
					httpError(w, 500, "check encrypted secrets failed: "+err.Error())
					return
				}
				if hasEncryptedRows {
					httpError(w, http.StatusConflict, "changing RELAY_SECRET_KEY would make existing encrypted secrets unreadable; keep the current value or rotate stored secrets manually first")
					return
				}
			}
		}
		if body.ImageRetentionPerLane != nil {
			if *body.ImageRetentionPerLane < 0 {
				httpError(w, 400, "image_retention_per_lane must be >= 0")
				return
			}
			updates["image_retention_per_lane"] = strconv.Itoa(*body.ImageRetentionPerLane)
		}
		if body.UnusedImageMaxAgeDays != nil {
			if *body.UnusedImageMaxAgeDays < 0 {
				httpError(w, 400, "unused_image_max_age_days must be >= 0")
				return
			}
			updates["unused_image_max_age_days"] = strconv.Itoa(*body.UnusedImageMaxAgeDays)
		}
		if body.LogRetentionDays != nil {
			if *body.LogRetentionDays < 0 {
				httpError(w, 400, "log_retention_days must be >= 0")
				return
			}
			updates["log_retention_days"] = strconv.Itoa(*body.LogRetentionDays)
		}
		if body.BuildCacheKeepGB != nil {
			if *body.BuildCacheKeepGB < 0 {
				httpError(w, 400, "build_cache_keep_gb must be >= 0")
				return
			}
			updates["build_cache_keep_gb"] = strconv.Itoa(*body.BuildCacheKeepGB)
		}
		if body.AppReadOnlyRootFS != nil {
			if *body.AppReadOnlyRootFS {
				updates["app_read_only_rootfs"] = "true"
			} else {
				updates["app_read_only_rootfs"] = "false"
			}
		}
		if body.AppRunAs != nil {
			updates["app_run_as"] = strings.TrimSpace(*body.AppRunAs)
		}
		corsChanged := false
		if body.CORSOrigins != nil {
			updates["cors_origins"] = strings.TrimSpace(*body.CORSOrigins)
			corsChanged = true
		}
		if body.RolloutReadyTimeoutSeconds != nil {
			if *body.RolloutReadyTimeoutSeconds < 0 {
				httpError(w, 400, "rollout_ready_timeout_seconds must be >= 0")
				return
			}
			updates["rollout_ready_timeout_seconds"] = strconv.Itoa(*body.RolloutReadyTimeoutSeconds)
		}
		if body.RolloutDrainSeconds != nil {
			if *body.RolloutDrainSeconds < 0 {
				httpError(w, 400, "rollout_drain_seconds must be >= 0")
				return
			}
			updates["rollout_drain_seconds"] = strconv.Itoa(*body.RolloutDrainSeconds)
		}
		if body.MaxUploadBytes != nil {
			if *body.MaxUploadBytes < 0 {
				httpError(w, 400, "max_upload_bytes must be >= 0")
				return
			}
			updates["max_upload_bytes"] = strconv.FormatInt(*body.MaxUploadBytes, 10)
		}
		if body.ACMEEmail != nil {
			updates["acme_email"] = strings.TrimSpace(*body.ACMEEmail)
			proxyChanged = true
		}
		if body.CloudflareAPIToken != nil {
			updates["cloudflare_api_token"] = strings.TrimSpace(*body.CloudflareAPIToken)
			proxyChanged = true
		}
		if body.MaxConcurrentBuilds != nil {
			updates["max_concurrent_builds"] = strings.TrimSpace(*body.MaxConcurrentBuilds)
		}
		previous := map[string]string{
			"base_domain":       s.serverConfigGet("base_domain"),
			"dashboard_host":    s.serverConfigGet("dashboard_host"),
			"acme_disabled":     s.serverConfigGet("acme_disabled"),
			"custom_host_rules": s.serverConfigGet("custom_host_rules"),
		}
		tx, err := s.db.Begin()
		if err != nil {
			httpError(w, 500, "db begin failed: "+err.Error())
			return
		}
		for key, value := range updates {
			if _, err := tx.Exec(
				`INSERT INTO server_config (key, value) VALUES (?, ?)
				 ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
				key, value,
			); err != nil {
				_ = tx.Rollback()
				httpError(w, 500, "db write failed: "+err.Error())
				return
			}
		}
		if err := tx.Commit(); err != nil {
			httpError(w, 500, "db write failed: "+err.Error())
			return
		}
		if newRelaySecretKey != "" && strings.TrimSpace(os.Getenv("RELAY_SECRET_KEY")) == "" {
			// The key stays out of relay.db, where the values it protects are.
			if err := writeRelaySecretKeyFile(filepath.Join(s.dataDir, relaySecretKeyFile), newRelaySecretKey); err != nil {
				httpError(w, 500, err.Error())
				return
			}
			s.setRelaySecretKey(newRelaySecretKey, "file")
		}
		if corsChanged {
			s.setCORSOrigins(parseAllowedOrigins(s.corsOriginsRaw()))
		}
		if proxyChanged {
			s.startACMEListener()
			if err := s.ensureGlobalProxy(); err != nil && globalProxyConfigApplied(err) {
				fmt.Fprintf(os.Stderr, "global proxy: %v\n", err)
			} else if err != nil {
				_ = s.writeServerConfig(previous)
				_ = s.ensureGlobalProxy()
				httpError(w, 500, "failed to refresh global proxy: "+err.Error())
				return
			}
		}
		writeJSON(w, 200, map[string]any{
			"base_domain":                     s.serverConfigGet("base_domain"),
			"dashboard_host":                  s.serverConfigGet("dashboard_host"),
			"acme_disabled":                   s.serverConfigGet("acme_disabled"),
			"custom_host_rules":               s.serverCustomHostRules(),
			"theme_name":                      s.serverConfigGet("theme_name"),
			"theme_css":                       s.serverConfigGet("theme_css"),
			"plugin_mutations_enabled":        s.pluginMutationsEnabled(),
			"relay_secret_key_configured":     s.relaySecretKeyConfigured(),
			"relay_secret_key_source":         s.relaySecretKeySource(),
			"doctor":                          s.buildDoctorReport(),
			"image_retention_per_lane":        s.imageRetentionPerLaneSetting(),
			"unused_image_max_age_days":       s.unusedImageMaxAgeDaysSetting(),
			"log_retention_days":              s.logRetentionDaysSetting(),
			"build_cache_keep_gb":             s.buildCacheKeepGBSetting(),
			"app_read_only_rootfs":            s.appReadOnlyRootFS(),
			"app_run_as":                      s.appRunAs(),
			"cors_origins":                    s.corsOriginsRaw(),
			"rollout_ready_timeout_seconds":   s.rolloutReadyTimeoutSecs(),
			"rollout_drain_seconds":           s.rolloutDrainSecs(),
			"max_upload_bytes":                s.maxUploadBytes(),
			"acme_email":                      s.acmeEmailSetting(),
			"cloudflare_api_token_configured": s.cloudflareAPITokenSetting() != "",
			"max_concurrent_builds":           s.maxConcurrentBuildsRaw(),
		})
	default:
		httpError(w, 405, "method not allowed")
	}
}

// handlePublicTheme handles GET /api/public/theme — no authentication required.
// Returns the active theme name and any custom CSS so the UI can apply it before login.
func (s *Server) handlePublicTheme(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, 405, "method not allowed")
		return
	}
	writeJSON(w, 200, map[string]string{
		"theme_name": s.serverConfigGet("theme_name"),
		"theme_css":  s.serverConfigGet("theme_css"),
	})
}

func (s *Server) writeServerConfig(values map[string]string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	for key, value := range values {
		if _, err := tx.Exec(
			`INSERT INTO server_config (key, value) VALUES (?, ?)
			 ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			key, strings.TrimSpace(value),
		); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// ---------------------- Projects API handler ----------------------

func (s *Server) handleProjects(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, 405, "method not allowed")
		return
	}
	var sess *UserSession
	if s.hasUsers() {
		sess = s.validateUserSession(r)
		if sess == nil {
			httpError(w, 401, "unauthorized")
			return
		}
	}

	const projectsQueryWithResources = `SELECT app, env, branch, COALESCE(current_image,'') <> '', COALESCE(engine,''), mode, host_port, COALESCE(host_port_explicit,0), service_port, public_host, COALESCE(public_hosts,''), COALESCE(active_slot,''), COALESCE(standby_slot,''), COALESCE(drain_until,0), COALESCE(traffic_mode,''), COALESCE(access_policy,''), COALESCE(ip_allowlist,''), COALESCE(expires_at,0), COALESCE(webhook_secret,''), COALESCE(notification_webhooks,''), COALESCE(traffic_split_percent,100), COALESCE(rollout_min_requests,25), COALESCE(rollout_error_percent,5), COALESCE(rollout_assess_seconds,300), COALESCE(rollout_started_at,0), COALESCE(rollout_deploy_id,''), COALESCE(rollout_status,''), repo_url, COALESCE(stopped,0), COALESCE(cpu_limit,''), COALESCE(mem_limit,''), COALESCE(resource_mode,''), COALESCE(buildpack_kind,'')
		FROM app_state ORDER BY app, env, branch`
	const projectsQueryLegacy = `SELECT app, env, branch, COALESCE(current_image,'') <> '', COALESCE(engine,''), mode, host_port, COALESCE(host_port_explicit,0), service_port, public_host, COALESCE(public_hosts,''), COALESCE(active_slot,''), COALESCE(standby_slot,''), COALESCE(drain_until,0), COALESCE(traffic_mode,''), COALESCE(access_policy,''), COALESCE(ip_allowlist,''), COALESCE(expires_at,0), COALESCE(webhook_secret,''), COALESCE(notification_webhooks,''), COALESCE(traffic_split_percent,100), COALESCE(rollout_min_requests,25), COALESCE(rollout_error_percent,5), COALESCE(rollout_assess_seconds,300), COALESCE(rollout_started_at,0), COALESCE(rollout_deploy_id,''), COALESCE(rollout_status,''), repo_url, COALESCE(stopped,0)
		FROM app_state ORDER BY app, env, branch`
	rows, err := s.db.Query(projectsQueryWithResources)
	hasResourceColumns := true
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "no such column") {
		rows, err = s.db.Query(projectsQueryLegacy)
		hasResourceColumns = false
	}
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	defer rows.Close()

	type ProjectEnv struct {
		HasDeployed          bool     `json:"has_deployed"`
		App                  string   `json:"app"`
		Env                  string   `json:"env"`
		Branch               string   `json:"branch"`
		Engine               string   `json:"engine,omitempty"`
		Mode                 string   `json:"mode"`
		HostPort             int      `json:"host_port"`
		HostPortExplicit     bool     `json:"host_port_explicit,omitempty"`
		ServicePort          int      `json:"service_port"`
		PublicHost           string   `json:"public_host"`
		PublicHosts          []string `json:"public_hosts,omitempty"`
		ActiveSlot           string   `json:"active_slot,omitempty"`
		StandbySlot          string   `json:"standby_slot,omitempty"`
		DrainUntil           int64    `json:"drain_until,omitempty"`
		TrafficMode          string   `json:"traffic_mode,omitempty"`
		AccessPolicy         string   `json:"access_policy,omitempty"`
		IPAllowlist          string   `json:"ip_allowlist,omitempty"`
		ExpiresAt            int64    `json:"expires_at,omitempty"`
		WebhookSecret        string   `json:"webhook_secret,omitempty"`
		NotificationWebhooks string   `json:"notification_webhooks,omitempty"`
		TrafficSplitPercent  int      `json:"traffic_split_percent,omitempty"`
		RolloutMinRequests   int      `json:"rollout_min_requests,omitempty"`
		RolloutErrorPercent  float64  `json:"rollout_error_percent,omitempty"`
		RolloutAssessSeconds int      `json:"rollout_assess_seconds,omitempty"`
		RolloutStartedAt     int64    `json:"rollout_started_at,omitempty"`
		RolloutDeployID      string   `json:"rollout_deploy_id,omitempty"`
		RolloutStatus        string   `json:"rollout_status,omitempty"`
		RepoURL              string   `json:"repo_url"`
		Stopped              bool     `json:"stopped,omitempty"`
		AccessRole           string   `json:"access_role,omitempty"`
		CPULimit             string   `json:"cpu_limit,omitempty"`
		MemLimit             string   `json:"mem_limit,omitempty"`
		ResourceMode         string   `json:"resource_mode,omitempty"`
		BuildpackKind        string   `json:"buildpack_kind,omitempty"`
		Replicas             int      `json:"replicas"`
		RunningReplicas      int      `json:"running_replicas,omitempty"`
		Variants             int      `json:"variants,omitempty"`
	}

	type ProjectInfo struct {
		Name     string           `json:"name"`
		Envs     []ProjectEnv     `json:"envs"`
		Services []ProjectService `json:"services"`
	}

	byApp := map[string]*ProjectInfo{}
	var lanes []ProjectEnv
	for rows.Next() {
		var pe ProjectEnv
		var publicHostsRaw string
		if hasResourceColumns {
			if err := rows.Scan(&pe.App, &pe.Env, &pe.Branch, &pe.HasDeployed, &pe.Engine, &pe.Mode,
				&pe.HostPort, &pe.HostPortExplicit, &pe.ServicePort, &pe.PublicHost, &publicHostsRaw, &pe.ActiveSlot, &pe.StandbySlot, &pe.DrainUntil, &pe.TrafficMode, &pe.AccessPolicy, &pe.IPAllowlist, &pe.ExpiresAt, &pe.WebhookSecret, &pe.NotificationWebhooks, &pe.TrafficSplitPercent, &pe.RolloutMinRequests, &pe.RolloutErrorPercent, &pe.RolloutAssessSeconds, &pe.RolloutStartedAt, &pe.RolloutDeployID, &pe.RolloutStatus, &pe.RepoURL, &pe.Stopped, &pe.CPULimit, &pe.MemLimit, &pe.ResourceMode, &pe.BuildpackKind); err != nil {
				continue
			}
		} else {
			if err := rows.Scan(&pe.App, &pe.Env, &pe.Branch, &pe.HasDeployed, &pe.Engine, &pe.Mode,
				&pe.HostPort, &pe.HostPortExplicit, &pe.ServicePort, &pe.PublicHost, &publicHostsRaw, &pe.ActiveSlot, &pe.StandbySlot, &pe.DrainUntil, &pe.TrafficMode, &pe.AccessPolicy, &pe.IPAllowlist, &pe.ExpiresAt, &pe.WebhookSecret, &pe.NotificationWebhooks, &pe.TrafficSplitPercent, &pe.RolloutMinRequests, &pe.RolloutErrorPercent, &pe.RolloutAssessSeconds, &pe.RolloutStartedAt, &pe.RolloutDeployID, &pe.RolloutStatus, &pe.RepoURL, &pe.Stopped); err != nil {
				continue
			}
		}
		pe.PublicHosts = parsePublicHosts(publicHostsRaw)
		lanes = append(lanes, pe)
	}
	// Close the rows before any other query. A query inside this loop needs a
	// second connection, and once every connection waits for one, they all hang.
	rows.Close()
	for _, pe := range lanes {
		pe.PublicHost, pe.PublicHosts = canonicalizePublicHosts(pe.PublicHost, pe.PublicHosts)
		pe.Engine = firstNonEmptyEngine(pe.Engine)
		pe.TrafficMode = firstNonEmpty(normalizeTrafficMode(pe.TrafficMode), s.lanePolicy(DeployEnv(pe.Env)).DefaultTrafficMode)
		pe.AccessPolicy = firstNonEmpty(normalizeAccessPolicy(pe.AccessPolicy), s.lanePolicy(DeployEnv(pe.Env)).DefaultAccessPolicy)
		if sess != nil {
			pe.AccessRole = s.effectiveLaneRole(sess, pe.App, DeployEnv(pe.Env))
			if !roleAtLeast(pe.AccessRole, "viewer") {
				continue
			}
		}
		if _, ok := byApp[pe.App]; !ok {
			byApp[pe.App] = &ProjectInfo{Name: pe.App, Envs: []ProjectEnv{}, Services: []ProjectService{}}
		}
		byApp[pe.App].Envs = append(byApp[pe.App].Envs, pe)
	}
	for _, proj := range byApp {
		for i := range proj.Envs {
			pe := &proj.Envs[i]
			topo := s.getLaneTopology(pe.App, DeployEnv(pe.Env), pe.Branch)
			pe.Replicas = topo.Replicas
			pe.RunningReplicas = topo.SlotPools[normalizeActiveSlot(pe.ActiveSlot)]
			if variants, err := s.listLaneVariants(pe.App, DeployEnv(pe.Env), pe.Branch); err == nil {
				for _, v := range variants {
					if v.Status == "running" {
						pe.Variants++
					}
				}
			}
		}
	}

	// Attach services to each project.
	for _, proj := range byApp {
		svcs, _ := s.db.Query(
			`SELECT project, name, type, branch, env, container, network, volume, env_key, env_val, COALESCE(image,''), COALESCE(port,0), COALESCE(host_port,0), COALESCE(spec_hash,'')
			FROM project_services WHERE project=?`, proj.Name,
		)
		if svcs != nil {
			var services []ProjectService
			for svcs.Next() {
				var ps ProjectService
				_ = svcs.Scan(&ps.Project, &ps.Name, &ps.Type, &ps.Branch, &ps.Env,
					&ps.Container, &ps.Network, &ps.Volume, &ps.EnvKey, &ps.EnvVal, &ps.Image, &ps.Port, &ps.HostPort, &ps.SpecHash)
				services = append(services, ps)
			}
			svcs.Close()
			for _, ps := range services {
				if sess != nil && !roleAtLeast(s.effectiveLaneRole(sess, ps.Project, DeployEnv(ps.Env)), "viewer") {
					continue
				}
				if ps.Container != "" {
					ps.Running = s.runtime.IsRunning(ps.Container)
				}
				proj.Services = append(proj.Services, ps)
			}
		}
	}

	out := make([]*ProjectInfo, 0, len(byApp))
	for _, v := range byApp {
		if len(v.Envs) == 0 && len(v.Services) == 0 {
			continue
		}
		out = append(out, v)
	}
	writeJSON(w, 200, out)
}

type projectLaneRecord struct {
	Env           DeployEnv
	Branch        string
	CurrentImage  string
	PreviousImage string
}

type projectDeployRecord struct {
	ID        string
	LogPath   string
	ImageTag  string
	PrevImage string
}

type projectSyncRecord struct {
	ID         string
	RepoDir    string
	StagingDir string
}

var errLaneNotFound = errors.New("lane not found")

func seedAllBaselineLanesEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("RELAY_SEED_BASELINE_LANES"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func baselineLaneSeedTargets(preferredEnv DeployEnv) []DeployEnv {
	preferredEnv = normalizeDeployEnv(string(preferredEnv))
	if preferredEnv == "" {
		preferredEnv = EnvProd
	}
	if seedAllBaselineLanesEnabled() {
		return baselineDeployEnvs()
	}
	return []DeployEnv{preferredEnv}
}

func (s *Server) ensureBaselineLanes(app string, branch string, preferredEnv DeployEnv, preferredRepoURL string, preferredEngine string) error {
	app = strings.TrimSpace(app)
	branch = strings.TrimSpace(branch)
	preferredEnv = normalizeDeployEnv(string(preferredEnv))
	preferredRepoURL = strings.TrimSpace(preferredRepoURL)
	if app == "" || branch == "" || s == nil || s.db == nil {
		return nil
	}

	baseEngine := firstNonEmptyEngine(preferredEngine)
	if baseEngine == "" {
		baseEngine = detectDefaultEngine()
	}

	for _, env := range baselineLaneSeedTargets(preferredEnv) {
		if existing, err := s.getAppState(app, env, branch); err == nil && existing != nil {
			continue
		}
		policy := s.lanePolicy(env)
		st := &AppState{
			App:          app,
			Env:          env,
			Branch:       branch,
			RepoURL:      "",
			Engine:       baseEngine,
			Mode:         policy.DefaultMode,
			TrafficMode:  policy.DefaultTrafficMode,
			AccessPolicy: policy.DefaultAccessPolicy,
			HostPort:     policy.DefaultHostPort,
			ServicePort:  3000,
		}
		if preferredRepoURL != "" && env == preferredEnv {
			st.RepoURL = preferredRepoURL
		}
		s.constrainAppState(st)
		if err := s.saveAppState(st); err != nil {
			return err
		}
	}

	// Keep unused baseline lanes fully off by default when only one lane is
	// seeded for a project (e.g. first deploy to prod).
	if !seedAllBaselineLanesEnabled() {
		for _, env := range baselineDeployEnvs() {
			if env == preferredEnv {
				continue
			}
			st, err := s.getAppState(app, env, branch)
			if err != nil || st == nil {
				continue
			}
			if strings.TrimSpace(st.CurrentImage) != "" || st.Stopped {
				continue
			}
			s.stopDockerAppLane(app, env, branch)
			_ = s.stopStationLane(app, env, branch)
			s.stopLaneServices(app, env, branch)
			st.Stopped = true
			s.constrainAppState(st)
			_ = s.saveAppState(st)
		}
	}
	return nil
}

func (s *Server) projectHasActiveWork(app string) bool {
	app = strings.TrimSpace(app)
	if app == "" {
		return false
	}

	found := false
	s.building.Range(func(k, _ any) bool {
		if strings.HasPrefix(k.(string), app+"__") {
			found = true
			return false
		}
		return true
	})
	if found {
		return true
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, deploy := range s.deploys {
		if deploy == nil || deploy.App != app {
			continue
		}
		if deploy.Status == StatusQueued || deploy.Status == StatusRunning {
			return true
		}
	}
	return false
}

func (s *Server) appLaneHasActiveWork(app string, env DeployEnv, branch string) bool {
	app = strings.TrimSpace(app)
	branch = strings.TrimSpace(branch)
	if !validDeployTarget(app, env, branch) {
		return false
	}

	lockKey := fmt.Sprintf("%s__%s__%s", app, env, branch)
	if _, ok := s.building.Load(lockKey); ok {
		return true
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, deploy := range s.deploys {
		if deploy == nil || deploy.App != app || deploy.Env != env || deploy.Branch != branch {
			continue
		}
		if deploy.Status == StatusQueued || deploy.Status == StatusRunning {
			return true
		}
	}
	return false
}

func (s *Server) deleteLaneData(app string, env DeployEnv, branch string) (map[string]int64, []string, error) {
	defer s.edgeRoutesChanged()
	app = strings.TrimSpace(app)
	branch = strings.TrimSpace(branch)
	if !validDeployTarget(app, env, branch) {
		return nil, nil, fmt.Errorf("app, branch, env required")
	}

	var lane projectLaneRecord
	lane.Env = env
	lane.Branch = branch
	hasLane := true
	if err := s.db.QueryRow(
		`SELECT COALESCE(current_image,''), COALESCE(previous_image,'')
		 FROM app_state WHERE app=? AND env=? AND branch=?`,
		app, string(env), branch,
	).Scan(&lane.CurrentImage, &lane.PreviousImage); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			hasLane = false
		} else {
			return nil, nil, fmt.Errorf("load lane state: %w", err)
		}
	}

	services := make([]ProjectService, 0, 8)
	serviceRows, err := s.db.Query(
		`SELECT project, name, type, branch, env, container, network, volume, env_key, env_val, COALESCE(image,''), COALESCE(port,0), COALESCE(host_port,0), COALESCE(spec_hash,'')
		 FROM project_services WHERE project=? AND env=? AND branch=?`,
		app, string(env), branch,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("load lane services: %w", err)
	}
	for serviceRows.Next() {
		var ps ProjectService
		if err := serviceRows.Scan(&ps.Project, &ps.Name, &ps.Type, &ps.Branch, &ps.Env, &ps.Container, &ps.Network, &ps.Volume, &ps.EnvKey, &ps.EnvVal, &ps.Image, &ps.Port, &ps.HostPort, &ps.SpecHash); err != nil {
			continue
		}
		services = append(services, ps)
	}
	serviceRows.Close()

	deploys := make([]projectDeployRecord, 0, 16)
	deployRows, err := s.db.Query(
		`SELECT id, COALESCE(log_path,''), COALESCE(image_tag,''), COALESCE(previous_image_tag,'')
		 FROM deploys WHERE app=? AND env=? AND branch=?`,
		app, string(env), branch,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("load lane deploys: %w", err)
	}
	for deployRows.Next() {
		var rec projectDeployRecord
		if err := deployRows.Scan(&rec.ID, &rec.LogPath, &rec.ImageTag, &rec.PrevImage); err != nil {
			continue
		}
		deploys = append(deploys, rec)
	}
	deployRows.Close()

	sessions := make([]projectSyncRecord, 0, 4)
	sessionRows, err := s.db.Query(
		`SELECT id, repo_dir, staging_dir FROM sync_sessions WHERE app=? AND env=? AND branch=?`,
		app, string(env), branch,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("load lane sync sessions: %w", err)
	}
	for sessionRows.Next() {
		var rec projectSyncRecord
		if err := sessionRows.Scan(&rec.ID, &rec.RepoDir, &rec.StagingDir); err != nil {
			continue
		}
		sessions = append(sessions, rec)
	}
	sessionRows.Close()

	if !hasLane && len(services) == 0 && len(deploys) == 0 && len(sessions) == 0 {
		return nil, nil, errLaneNotFound
	}

	warnings := make([]string, 0, 8)
	images := map[string]struct{}{}
	networks := map[string]struct{}{}
	workspaces := map[string]struct{}{}
	logs := map[string]struct{}{}
	edgeConfigs := map[string]struct{}{}
	volumes := map[string]struct{}{}

	// Station first: if it cannot stop the lane, nothing has been deleted yet
	// and the deletion can be repeated. The lock keeps drain timers out.
	lock := s.edgeProxyLock(app, env, branch)
	lock.Lock()
	defer lock.Unlock()
	if err := s.clearStationLane(app, env, branch); err != nil {
		return nil, nil, fmt.Errorf("lane was not deleted: %w", err)
	}
	s.runtime.Remove(directProxyContainerName(app, env, branch))
	s.runtime.Remove(appBaseContainerName(app, env, branch))
	s.removeSlotContainers(s.runtime, app, env, branch, "blue")
	s.removeSlotContainers(s.runtime, app, env, branch, "green")
	s.stopLaneVariants(app, env, branch, true) // also forgets how many replicas each slot had
	networks[appNetworkName(app, env, branch)] = struct{}{}
	workspaces[filepath.Join(s.workspacesDir, fmt.Sprintf("%s__%s__%s", safe(app), safe(string(env)), safe(branch)))] = struct{}{}
	edgeConfigs[s.edgeProxyConfigPath(app, env, branch)] = struct{}{}
	if lane.CurrentImage != "" {
		images[lane.CurrentImage] = struct{}{}
	}
	if lane.PreviousImage != "" {
		images[lane.PreviousImage] = struct{}{}
	}

	for _, svc := range services {
		s.removeProjectServiceContainers(svc)
		if stationOwnsService(svc) {
			continue
		} // Retain private data and credentials until explicit decommission.
		if svc.Network != "" {
			networks[svc.Network] = struct{}{}
		}
		if svc.Volume != "" {
			volumes[svc.Volume] = struct{}{}
		}
	}

	for _, dep := range deploys {
		if dep.LogPath != "" {
			logs[dep.LogPath] = struct{}{}
		}
		if dep.ImageTag != "" {
			images[dep.ImageTag] = struct{}{}
		}
		if dep.PrevImage != "" {
			images[dep.PrevImage] = struct{}{}
		}
	}

	for _, sess := range sessions {
		if pathWithinBase(s.workspacesDir, sess.RepoDir) {
			workspaces[filepath.Dir(sess.RepoDir)] = struct{}{}
		}
		if pathWithinBase(s.workspacesDir, sess.StagingDir) {
			workspaces[filepath.Dir(sess.StagingDir)] = struct{}{}
		}
	}

	for path := range logs {
		if !pathWithinBase(s.logsDir, path) {
			warnings = append(warnings, fmt.Sprintf("skipped log cleanup outside logs dir: %s", path))
			continue
		}
		_ = os.Remove(path)
	}

	for path := range workspaces {
		if !pathWithinBase(s.workspacesDir, path) {
			warnings = append(warnings, fmt.Sprintf("skipped workspace cleanup outside workspaces dir: %s", path))
			continue
		}
		_ = os.RemoveAll(path)
	}

	edgeProxyDir := filepath.Join(s.dataDir, "edge-proxy")
	for path := range edgeConfigs {
		if !pathWithinBase(edgeProxyDir, path) {
			warnings = append(warnings, fmt.Sprintf("skipped edge proxy cleanup outside edge-proxy dir: %s", path))
			continue
		}
		_ = os.Remove(path)
		_ = os.Remove(path + ".loaded")
	}

	warnings = append(warnings, s.removeLaneVolumes(volumes)...)
	warnings = append(warnings, s.retainedVolumeWarnings(app, env, branch, services, volumes)...)
	for network := range networks {
		s.runtime.RemoveNetwork(network)
		if s.stationRuntime != nil {
			s.stationRuntime.RemoveNetwork(network)
		}
	}
	inUse := s.laneImages(app, string(env), branch)
	for image := range images {
		if _, ok := inUse[image]; ok {
			continue // promoted to a lane that still runs or rolls back to it
		}
		s.runtime.RemoveImage(image)
		_ = os.RemoveAll(stationSnapshotDir(image))
		_, _ = s.db.Exec(`DELETE FROM image_runtime WHERE image=?`, image)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, warnings, fmt.Errorf("begin delete lane transaction: %w", err)
	}

	execDelete := func(query string, args ...any) (int64, error) {
		res, err := tx.Exec(query, args...)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		return n, nil
	}

	deployRequestCount, err := execDelete(`DELETE FROM deploy_requests WHERE app=? AND env=? AND branch=?`, app, string(env), branch)
	if err != nil {
		_ = tx.Rollback()
		return nil, warnings, fmt.Errorf("delete deploy requests: %w", err)
	}
	deployCount, err := execDelete(`DELETE FROM deploys WHERE app=? AND env=? AND branch=?`, app, string(env), branch)
	if err != nil {
		_ = tx.Rollback()
		return nil, warnings, fmt.Errorf("delete deploys: %w", err)
	}
	appStateCount, err := execDelete(`DELETE FROM app_state WHERE app=? AND env=? AND branch=?`, app, string(env), branch)
	if err != nil {
		_ = tx.Rollback()
		return nil, warnings, fmt.Errorf("delete app state: %w", err)
	}
	secretCount, err := execDelete(`DELETE FROM app_secrets WHERE app=? AND env=? AND branch=?`, app, string(env), branch)
	if err != nil {
		_ = tx.Rollback()
		return nil, warnings, fmt.Errorf("delete app secrets: %w", err)
	}
	credentialCount, err := execDelete(`DELETE FROM service_credentials WHERE project=? AND env=? AND branch=?`, app, string(env), branch)
	if err != nil {
		_ = tx.Rollback()
		return nil, warnings, fmt.Errorf("delete service credentials: %w", err)
	}
	serviceStateCount, err := execDelete(`DELETE FROM project_services WHERE project=? AND env=? AND branch=?`, app, string(env), branch)
	if err != nil {
		_ = tx.Rollback()
		return nil, warnings, fmt.Errorf("delete service state: %w", err)
	}
	serviceSpecCount, err := execDelete(`DELETE FROM project_service_specs WHERE project=? AND env=? AND branch=?`, app, string(env), branch)
	if err != nil {
		_ = tx.Rollback()
		return nil, warnings, fmt.Errorf("delete service specs: %w", err)
	}
	sessionCount, err := execDelete(`DELETE FROM sync_sessions WHERE app=? AND env=? AND branch=?`, app, string(env), branch)
	if err != nil {
		_ = tx.Rollback()
		return nil, warnings, fmt.Errorf("delete sync sessions: %w", err)
	}
	promotionCount, err := execDelete(
		`DELETE FROM promotions
		  WHERE app=? AND ((source_env=? AND source_branch=?) OR (target_env=? AND target_branch=?))`,
		app, string(env), branch, string(env), branch,
	)
	if err != nil {
		_ = tx.Rollback()
		return nil, warnings, fmt.Errorf("delete promotions: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, warnings, fmt.Errorf("commit delete lane transaction: %w", err)
	}

	s.mu.Lock()
	for id, deploy := range s.deploys {
		if deploy != nil && deploy.App == app && deploy.Env == env && deploy.Branch == branch {
			delete(s.deploys, id)
		}
	}
	s.mu.Unlock()

	s.syncMu.Lock()
	for id, sess := range s.syncSessions {
		if sess != nil && sess.App == app && sess.Env == env && sess.Branch == branch {
			delete(s.syncSessions, id)
		}
	}
	s.syncMu.Unlock()

	s.broadcastSnapshot()
	go func() { _ = s.ensureGlobalProxy() }()

	return map[string]int64{
		"lanes":               appStateCount,
		"deploys":             deployCount,
		"deploy_requests":     deployRequestCount,
		"secrets":             secretCount,
		"service_credentials": credentialCount,
		"service_states":      serviceStateCount,
		"service_specs":       serviceSpecCount,
		"sync_sessions":       sessionCount,
		"promotions":          promotionCount,
		"runtime_services":    int64(len(services)),
	}, warnings, nil
}

func (s *Server) handleLaneDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, 405, "method not allowed")
		return
	}

	var req LaneDeleteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, 400, "invalid json")
		return
	}
	req.Env = normalizeDeployEnv(string(req.Env))
	if !validDeployTarget(req.App, req.Env, req.Branch) {
		httpError(w, 400, "app, branch, env required")
		return
	}
	if _, ok := s.requireLaneAccess(w, r, req.App, req.Env, "deployer"); !ok {
		return
	}
	if strings.TrimSpace(req.Confirm) != "DELETE" {
		httpError(w, 400, "confirm must be DELETE")
		return
	}
	if s.appLaneHasActiveWork(req.App, req.Env, req.Branch) {
		httpError(w, 409, "cannot delete a lane while deploys are queued or running")
		return
	}
	release, ok := s.claimLane(req.App, req.Env, req.Branch)
	if !ok {
		httpError(w, 409, "another start, stop or restart is running on this lane; try again when it finishes")
		return
	}
	defer release()

	summary, warnings, err := s.deleteLaneData(req.App, req.Env, req.Branch)
	if err != nil {
		if errors.Is(err, errLaneNotFound) {
			httpError(w, 404, "lane not found")
			return
		}
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{
		"status":   "deleted",
		"app":      req.App,
		"env":      req.Env,
		"branch":   req.Branch,
		"summary":  summary,
		"warnings": warnings,
	})
}

func (s *Server) handleProjectDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, 405, "method not allowed")
		return
	}

	var body ProjectDeleteRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, 400, "invalid json")
		return
	}
	body.App = strings.TrimSpace(body.App)
	if body.App == "" {
		httpError(w, 400, "app required")
		return
	}
	if s.projectHasActiveWork(body.App) {
		httpError(w, 409, "cannot delete a project while deploys are queued or running")
		return
	}

	summary, warnings, err := s.deleteProjectData(body.App)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{
		"status":   "deleted",
		"app":      body.App,
		"summary":  summary,
		"warnings": warnings,
	})
}

func (s *Server) deleteProjectData(app string) (map[string]int64, []string, error) {
	defer s.edgeRoutesChanged()
	app = strings.TrimSpace(app)
	if app == "" {
		return nil, nil, fmt.Errorf("app required")
	}

	lanes := make([]projectLaneRecord, 0, 4)
	laneRows, err := s.db.Query(
		`SELECT env, branch, COALESCE(current_image,''), COALESCE(previous_image,'')
		FROM app_state WHERE app=?`,
		app,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("load project lanes: %w", err)
	}
	for laneRows.Next() {
		var rec projectLaneRecord
		var envS string
		if err := laneRows.Scan(&envS, &rec.Branch, &rec.CurrentImage, &rec.PreviousImage); err != nil {
			continue
		}
		rec.Env = DeployEnv(envS)
		lanes = append(lanes, rec)
	}
	laneRows.Close()

	services := make([]ProjectService, 0, 8)
	serviceRows, err := s.db.Query(
		`SELECT project, name, type, branch, env, container, network, volume, env_key, env_val, COALESCE(image,''), COALESCE(port,0), COALESCE(host_port,0), COALESCE(spec_hash,'')
		FROM project_services WHERE project=?`,
		app,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("load project services: %w", err)
	}
	for serviceRows.Next() {
		var ps ProjectService
		if err := serviceRows.Scan(&ps.Project, &ps.Name, &ps.Type, &ps.Branch, &ps.Env, &ps.Container, &ps.Network, &ps.Volume, &ps.EnvKey, &ps.EnvVal, &ps.Image, &ps.Port, &ps.HostPort, &ps.SpecHash); err != nil {
			continue
		}
		services = append(services, ps)
	}
	serviceRows.Close()

	deploys := make([]projectDeployRecord, 0, 16)
	deployRows, err := s.db.Query(
		`SELECT id, COALESCE(log_path,''), COALESCE(image_tag,''), COALESCE(previous_image_tag,'')
		FROM deploys WHERE app=?`,
		app,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("load project deploys: %w", err)
	}
	for deployRows.Next() {
		var rec projectDeployRecord
		if err := deployRows.Scan(&rec.ID, &rec.LogPath, &rec.ImageTag, &rec.PrevImage); err != nil {
			continue
		}
		deploys = append(deploys, rec)
	}
	deployRows.Close()

	sessions := make([]projectSyncRecord, 0, 4)
	sessionRows, err := s.db.Query(
		`SELECT id, repo_dir, staging_dir FROM sync_sessions WHERE app=?`,
		app,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("load project sync sessions: %w", err)
	}
	for sessionRows.Next() {
		var rec projectSyncRecord
		if err := sessionRows.Scan(&rec.ID, &rec.RepoDir, &rec.StagingDir); err != nil {
			continue
		}
		sessions = append(sessions, rec)
	}
	sessionRows.Close()

	if len(lanes) == 0 && len(services) == 0 && len(deploys) == 0 && len(sessions) == 0 {
		return nil, nil, fmt.Errorf("project not found")
	}

	warnings := make([]string, 0, 8)
	images := map[string]struct{}{}
	networks := map[string]struct{}{}
	workspaces := map[string]struct{}{}
	logs := map[string]struct{}{}
	edgeConfigs := map[string]struct{}{}
	volumes := map[string]struct{}{}

	for _, lane := range lanes {
		lock := s.edgeProxyLock(app, lane.Env, lane.Branch)
		lock.Lock()
		defer lock.Unlock()
	}
	for _, lane := range lanes {
		if err := s.clearStationLane(app, lane.Env, lane.Branch); err != nil {
			return nil, nil, fmt.Errorf("project was not deleted: %w", err)
		}
	}
	for _, svc := range services {
		if stationOwnsService(svc) && s.stationRuntime != nil { // a lane that has no state row
			if err := s.stopStationContainer(svc.Container); err != nil {
				return nil, nil, fmt.Errorf("project was not deleted: %w", err)
			}
		}
	}
	for _, lane := range lanes {
		s.runtime.Remove(directProxyContainerName(app, lane.Env, lane.Branch))
		s.runtime.Remove(appBaseContainerName(app, lane.Env, lane.Branch))
		s.removeSlotContainers(s.runtime, app, lane.Env, lane.Branch, "blue")
		s.removeSlotContainers(s.runtime, app, lane.Env, lane.Branch, "green")
		s.stopLaneVariants(app, lane.Env, lane.Branch, true)
		networks[appNetworkName(app, lane.Env, lane.Branch)] = struct{}{}
		workspaces[filepath.Join(s.workspacesDir, fmt.Sprintf("%s__%s__%s", safe(app), safe(string(lane.Env)), safe(lane.Branch)))] = struct{}{}
		edgeConfigs[s.edgeProxyConfigPath(app, lane.Env, lane.Branch)] = struct{}{}
		if lane.CurrentImage != "" {
			images[lane.CurrentImage] = struct{}{}
		}
		if lane.PreviousImage != "" {
			images[lane.PreviousImage] = struct{}{}
		}
	}

	for _, svc := range services {
		s.removeProjectServiceContainers(svc)
		if stationOwnsService(svc) {
			continue
		} // Retain private data and credentials until explicit decommission.
		if svc.Network != "" {
			networks[svc.Network] = struct{}{}
		}
		if svc.Volume != "" {
			volumes[svc.Volume] = struct{}{}
		}
	}

	for _, dep := range deploys {
		if dep.LogPath != "" {
			logs[dep.LogPath] = struct{}{}
		}
		if dep.ImageTag != "" {
			images[dep.ImageTag] = struct{}{}
		}
		if dep.PrevImage != "" {
			images[dep.PrevImage] = struct{}{}
		}
	}

	for _, sess := range sessions {
		if pathWithinBase(s.workspacesDir, sess.RepoDir) {
			workspaces[filepath.Dir(sess.RepoDir)] = struct{}{}
		}
		if pathWithinBase(s.workspacesDir, sess.StagingDir) {
			workspaces[filepath.Dir(sess.StagingDir)] = struct{}{}
		}
	}

	for path := range logs {
		if !pathWithinBase(s.logsDir, path) {
			warnings = append(warnings, fmt.Sprintf("skipped log cleanup outside logs dir: %s", path))
			continue
		}
		_ = os.Remove(path)
	}

	for path := range workspaces {
		if !pathWithinBase(s.workspacesDir, path) {
			warnings = append(warnings, fmt.Sprintf("skipped workspace cleanup outside workspaces dir: %s", path))
			continue
		}
		_ = os.RemoveAll(path)
	}

	edgeProxyDir := filepath.Join(s.dataDir, "edge-proxy")
	for path := range edgeConfigs {
		if !pathWithinBase(edgeProxyDir, path) {
			warnings = append(warnings, fmt.Sprintf("skipped edge proxy cleanup outside edge-proxy dir: %s", path))
			continue
		}
		_ = os.Remove(path)
		_ = os.Remove(path + ".loaded")
	}

	warnings = append(warnings, s.removeLaneVolumes(volumes)...)
	for _, lane := range lanes {
		warnings = append(warnings, s.retainedVolumeWarnings(app, lane.Env, lane.Branch, services, volumes)...)
	}
	for network := range networks {
		s.runtime.RemoveNetwork(network)
		if s.stationRuntime != nil {
			s.stationRuntime.RemoveNetwork(network)
		}
	}
	inUse := s.laneImages(app, "", "")
	for image := range images {
		if _, ok := inUse[image]; ok {
			continue // promoted to a lane that still runs or rolls back to it
		}
		s.runtime.RemoveImage(image)
		_ = os.RemoveAll(stationSnapshotDir(image))
		_, _ = s.db.Exec(`DELETE FROM image_runtime WHERE image=?`, image)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, warnings, fmt.Errorf("begin delete transaction: %w", err)
	}

	execDelete := func(query string, args ...any) (int64, error) {
		res, err := tx.Exec(query, args...)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		return n, nil
	}

	deployRequestCount, err := execDelete(`DELETE FROM deploy_requests WHERE app=?`, app)
	if err != nil {
		_ = tx.Rollback()
		return nil, warnings, fmt.Errorf("delete deploy requests: %w", err)
	}
	deployCount, err := execDelete(`DELETE FROM deploys WHERE app=?`, app)
	if err != nil {
		_ = tx.Rollback()
		return nil, warnings, fmt.Errorf("delete deploys: %w", err)
	}
	appStateCount, err := execDelete(`DELETE FROM app_state WHERE app=?`, app)
	if err != nil {
		_ = tx.Rollback()
		return nil, warnings, fmt.Errorf("delete app state: %w", err)
	}
	secretCount, err := execDelete(`DELETE FROM app_secrets WHERE app=?`, app)
	if err != nil {
		_ = tx.Rollback()
		return nil, warnings, fmt.Errorf("delete app secrets: %w", err)
	}
	credentialCount, err := execDelete(`DELETE FROM service_credentials WHERE project=?`, app)
	if err != nil {
		_ = tx.Rollback()
		return nil, warnings, fmt.Errorf("delete service credentials: %w", err)
	}
	serviceStateCount, err := execDelete(`DELETE FROM project_services WHERE project=?`, app)
	if err != nil {
		_ = tx.Rollback()
		return nil, warnings, fmt.Errorf("delete service state: %w", err)
	}
	serviceSpecCount, err := execDelete(`DELETE FROM project_service_specs WHERE project=?`, app)
	if err != nil {
		_ = tx.Rollback()
		return nil, warnings, fmt.Errorf("delete service specs: %w", err)
	}
	sessionCount, err := execDelete(`DELETE FROM sync_sessions WHERE app=?`, app)
	if err != nil {
		_ = tx.Rollback()
		return nil, warnings, fmt.Errorf("delete sync sessions: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, warnings, fmt.Errorf("commit delete transaction: %w", err)
	}

	s.mu.Lock()
	for id, deploy := range s.deploys {
		if deploy != nil && deploy.App == app {
			delete(s.deploys, id)
		}
	}
	s.mu.Unlock()

	s.syncMu.Lock()
	for id, sess := range s.syncSessions {
		if sess != nil && sess.App == app {
			delete(s.syncSessions, id)
		}
	}
	s.syncMu.Unlock()

	s.building.Range(func(k, _ any) bool {
		if strings.HasPrefix(k.(string), app+"__") {
			s.building.Delete(k)
		}
		return true
	})

	s.broadcastSnapshot()
	go func() { _ = s.ensureGlobalProxy() }()

	return map[string]int64{
		"lanes":               appStateCount,
		"deploys":             deployCount,
		"deploy_requests":     deployRequestCount,
		"secrets":             secretCount,
		"service_credentials": credentialCount,
		"service_states":      serviceStateCount,
		"service_specs":       serviceSpecCount,
		"sync_sessions":       sessionCount,
		"runtime_services":    int64(len(services)),
	}, warnings, nil
}

// ---------------------- Main ----------------------

func main() {
	setupMemoryLimits()

	runArgs := os.Args[1:]
	if len(os.Args) > 1 {
		switch runArgs[0] {
		case "service":
			if err := handleServiceCommand(runArgs[1:]); err != nil {
				dieService(err.Error())
			}
			return
		case "version", "--version", "-version":
			fmt.Println(relaydVersionLine())
			return
		}
	}

	runCfg, err := parseRelaydRunArgs(runArgs)
	if err != nil {
		if strings.Contains(err.Error(), "Usage:\n\trelayd") {
			fmt.Println(err.Error())
			return
		}
		fmt.Fprintln(os.Stderr, "error:", err)
		fmt.Fprintln(os.Stderr)
		fmt.Fprint(os.Stderr, relaydRunUsage)
		os.Exit(2)
	}
	if runCfg.ShowVersion {
		fmt.Println(relaydVersionLine())
		return
	}

	// Only the long-running server should have startup side effects —
	// `relayd version`/`relayd service` must not provision swapfiles or
	// spawn samplers.
	_ = maybeEnableAutoSwap()
	startMemorySampler()

	dataDir := getenv("RELAY_DATA_DIR", "./data")
	if runCfg.DataDir != "" {
		dataDir = runCfg.DataDir
	}
	apiToken := getenv("RELAY_TOKEN", "")

	absDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		panic(fmt.Errorf("failed to abs data dir: %w", err))
	}
	dataDir = absDataDir

	if err := os.MkdirAll(dataDir, 0755); err != nil {
		panic(fmt.Errorf("failed to create data dir: %w", err))
	}

	if apiToken == "" {
		var created bool
		apiToken, created = loadOrCreateToken(dataDir)
		if created {
			fmt.Println("Relay token (save this):", apiToken)
		}
	}

	dbPath := filepath.Join(dataDir, "relay.db")
	sqliteStore, err := openSQLiteStore(dbPath)
	if err != nil {
		panic(err)
	}
	db := sqliteStore.Primary
	analyticsDB := sqliteStore.Analytics
	relayDBKey, err := loadOrCreateRelayDBKey(dataDir)
	if err != nil {
		panic(fmt.Errorf("initialize RelayDB credential key: %w", err))
	}

	rawSecretKey, secretKeySource, err := loadRelaySecretKey(db, dataDir, os.Getenv("RELAY_SECRET_KEY"))
	if err != nil {
		panic(fmt.Errorf("initialize secret key: %w", err))
	}

	s := &Server{
		deploys:               make(map[string]*Deploy),
		queue:                 make(chan DeployJob, 1000),
		syncSessions:          make(map[string]*SyncSession),
		dataDir:               dataDir,
		workspacesDir:         filepath.Join(dataDir, "workspaces"),
		logsDir:               filepath.Join(dataDir, "logs"),
		pluginsDir:            filepath.Join(dataDir, "plugins"),
		acmeWebroot:           filepath.Join(dataDir, "acme-webroot"),
		caddyLogsDir:          filepath.Join(dataDir, "caddy-logs"),
		httpAddr:              getenv("RELAY_ADDR", ":8080"),
		corsOrigins:           map[string]struct{}{},
		allowAllCORS:          false,
		enablePluginMutations: getenvBool("RELAY_ENABLE_PLUGIN_MUTATIONS", false),
		db:                    db,
		analyticsDB:           analyticsDB,
		relayDB:               newRelayDBManager(db, relayDBKey, hostTotalMemMB),
		apiToken:              apiToken,
		secretKey:             deriveRelaySecretKey(rawSecretKey),
		secretKeySource:       secretKeySource,
		buildpacks:            defaultBuildpacks(),
		buildCancels:          make(map[string]context.CancelFunc),
		webhookHits:           make(map[string][]time.Time),
		loginHitsByIP:         make(map[string][]time.Time),
		loginHitsByUser:       make(map[string][]time.Time),
		rolloutWatches:        make(map[string]struct{}),
		eventsChans:           make(map[chan []byte]struct{}),
		runtime:               &DockerRuntime{},
		stationRuntime:        newStationRuntime(dataDir),
	}
	if converted, err := s.protectStoredSecrets(); err != nil {
		fmt.Fprintf(os.Stderr, "secrets: %v\n", err)
	} else if converted > 0 {
		fmt.Printf("secrets: encrypted %d value(s) that were stored as plain text\n", converted)
	}
	s.setCORSOrigins(parseAllowedOrigins(s.corsOriginsRaw()))
	if err := s.initCloud(runCfg); err != nil {
		panic(err)
	}

	mustMkdir(s.workspacesDir)
	mustMkdir(s.logsDir)
	mustMkdir(s.pluginsDir)
	mustMkdir(s.acmeWebroot)
	mustMkdir(s.caddyLogsDir)
	mustMkdir(s.pluginBuildpacksDir())
	if err := s.reloadBuildpacks(); err != nil {
		panic(err)
	}

	_ = s.loadSessionsFromDB()
	_ = s.loadDeploysFromDB()
	_ = s.reconcileStaleDeploysOnStartup()
	if runtime.GOOS == "linux" {
		var active bool
		if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM app_state WHERE engine IN ('station','vessel') AND stopped=0 AND current_image <> '')").Scan(&active); err == nil && active {
			go func() {
				if err := ensureStationReady(context.Background(), nil); err != nil {
					fmt.Fprintf(os.Stderr, "restore Station: %v\n", err)
				}
			}()
		}
	}
	_ = s.resumeRolloutWatches()
	if err := s.renewEdgePresence(); err != nil {
		fmt.Fprintf(os.Stderr, "renew sessions: %v\n", err)
	}
	_ = s.resumeSessionDrains()
	if err := s.resumeLaneDrains(); err != nil {
		fmt.Fprintf(os.Stderr, "resume lane drains: %v\n", err)
	}
	_, _ = s.repairLegacyAppHostPortsFromRuntime()

	// Set before any worker starts: proxy configs written without the address
	// have nothing to ask for access decisions.
	addr := getenv("RELAY_ADDR", ":8080")
	if runCfg.Addr != "" {
		addr = runCfg.Addr
	}
	s.httpAddr = addr

	// Restore global domain proxy state from DB
	go func() { _ = s.ensureGlobalProxy() }()
	go superviseWorker("lane-expiry", s.runLaneExpiryWorker)
	go s.runHousekeepingWorker()
	go superviseWorker("slot-reconciler", s.runSlotReconciler)
	go superviseWorker("rollout-intent-reconciler", s.runRolloutIntentReconciler)
	s.recoverBackups()
	go superviseWorker("database-backups", s.runBackupWorker)
	go superviseWorker("edge-healer", s.runEdgeHealer)
	go runGuarded("warm-images", s.warmBuildpackBaseImages)

	// Shared hosting must favor traffic over deployment throughput. A worker
	// can run a Docker build, so use one worker by default through 4 GB of RAM;
	// this avoids two builds independently starving the reverse proxy or a live
	// app. Dedicated build capacity can opt in to more concurrency.
	n := deployWorkerCount(runtime.NumCPU(), hostTotalMemMB(), os.Getenv("RELAY_MAX_CONCURRENT_BUILDS"))
	s.worker(n)

	mux := http.NewServeMux()
	s.registerNetworkControlRoutes(mux)
	mux.Handle("/.well-known/acme-challenge/",
		http.StripPrefix("/.well-known/acme-challenge/",
			http.FileServer(http.Dir(s.acmeWebroot))))

	// UI
	uiRoot, _ := fs.Sub(uiFS, "ui")
	uiHandler := uiAssetHandler(uiRoot)
	mux.Handle("/dashboard/", http.StripPrefix("/dashboard/", uiPageHandler(uiRoot)))
	mux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/relay-app-icon.png", http.StatusMovedPermanently)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			redirectToDashboard(w, r)
			return
		}
		// Fallback for SPA or other files if they are in root
		uiHandler.ServeHTTP(w, r)
	})

	// Unix-domain socket (local control transport)
	// The socket is the recommended transport for the relay CLI when both the
	// CLI and server run on the same machine.  No HTTP overhead, no token needed
	// (filesystem ACL provides authentication), and traffic never hits the
	// network stack.  Set RELAY_SOCKET="" to disable.
	socketPath := getenv("RELAY_SOCKET", filepath.Join(dataDir, "relay.sock"))
	if runCfg.DisableSocket {
		socketPath = ""
	} else if runCfg.SocketPath != "" {
		socketPath = runCfg.SocketPath
	}
	s.socketPath = socketPath
	if socketPath != "" {
		// Remove stale socket from a previous run.
		_ = os.Remove(socketPath)
		ln, sockErr := net.Listen("unix", socketPath)
		if sockErr != nil {
			fmt.Fprintf(os.Stderr, "warn: unix socket unavailable (%v); API reachable via HTTP only\n", sockErr)
		} else {
			if err := os.Chmod(socketPath, 0600); err != nil {
				fmt.Fprintf(os.Stderr, "warn: could not chmod socket: %v\n", err)
			}
			// UI assets stay on TCP; local control routes share one registration module.
			sockMux := http.NewServeMux()
			s.registerLocalControlRoutes(sockMux)
			socketServer := &http.Server{
				Handler:           sockMux,
				ReadHeaderTimeout: 10 * time.Second,
				ReadTimeout:       60 * time.Second,
				IdleTimeout:       300 * time.Second,
				// ConnContext stamps every connection with ctxKeySocket=true so
				// the auth middleware can skip token validation.
				ConnContext: func(ctx context.Context, c net.Conn) context.Context {
					return context.WithValue(ctx, ctxKeySocket, true)
				},
			}
			fmt.Println("Relay API socket :", socketPath)
			go func() {
				if err := socketServer.Serve(ln); err != nil && err != http.ErrServerClosed {
					fmt.Fprintf(os.Stderr, "socket server error: %v\n", err)
				}
			}()
		}
	}

	// ── TCP HTTP server (UI + full API for remote / webhook access) ───────────
	// Start the lightweight ACME / HTTP-01 listener on :80 (best-effort; if
	// the port is already taken by Caddy via Docker, it logs a notice and
	// continues without it).
	go s.startACMEListener()
	// Tail Caddy access logs and aggregate per-request analytics.
	go superviseWorker("log-tailer", s.startLogTailer)
	// Per-lane edge proxy logs: the source of truth for app traffic (covers
	// port-mode lanes Caddy never sees, and carries slot/variant/latency).
	go superviseWorker("edge-analytics", s.startEdgeAnalytics)
	if s.cloud != nil && s.cloud.agentEnabled {
		go superviseWorker("cloud-agent", s.runCloudAgentLoop)
	}
	httpServer := &http.Server{
		Addr:    addr,
		Handler: s.withCORS(mux),
		// ReadHeaderTimeout guards against Slowloris-style attacks.
		ReadHeaderTimeout: 10 * time.Second,
		// Session-proxied uploads can outlast a fixed server-wide read limit.
		// The header limit above still protects connection setup.
		ReadTimeout: 0,
		// Do NOT set WriteTimeout – it would kill long-lived SSE log streams.
		// Individual handlers use http.ResponseController to extend deadlines.
		IdleTimeout: 120 * time.Second,
	}
	fmt.Println("Relay Agent listening on", addr)
	stopped := stopGracefully(httpServer)
	if err := httpServer.ListenAndServe(); err != nil {
		if errors.Is(err, http.ErrServerClosed) {
			<-stopped
			_ = s.flushEdgePresence()
			return
		}
		if strings.Contains(strings.ToLower(err.Error()), "address already in use") {
			fmt.Fprintln(os.Stderr, "error: cannot start relayd because the listen address is already in use:", addr)
			fmt.Fprintln(os.Stderr, "fix:")
			fmt.Fprintln(os.Stderr, "  1) stop the existing process using this port")
			fmt.Fprintln(os.Stderr, "  2) or start relayd on another port, for example:")
			fmt.Fprintln(os.Stderr, "     relayd --port 9090")
			fmt.Fprintln(os.Stderr, "     RELAY_ADDR=:9090 relayd")
			os.Exit(1)
		}
		panic(err)
	}
}

type relaydServiceConfig struct {
	Name    string
	User    string
	Group   string
	DataDir string
	Addr    string
	BinPath string
}

func defaultServiceConfig() relaydServiceConfig {
	binPath, _ := os.Executable()
	if binPath == "" {
		binPath = "relayd"
	}
	return relaydServiceConfig{
		Name:    "relayd",
		User:    "root",
		Group:   "root",
		DataDir: "/var/lib/relayd",
		Addr:    ":8080",
		BinPath: binPath,
	}
}

func handleServiceCommand(args []string) error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("service command is only supported on Linux")
	}
	if len(args) == 0 {
		fmt.Print(relaydServiceUsage)
		return nil
	}

	mode := strings.ToLower(strings.TrimSpace(args[0]))
	cfg, err := parseServiceFlags(args[1:])
	if err != nil {
		return err
	}

	switch mode {
	case "unit":
		fmt.Print(renderSystemdUnit(cfg))
		return nil
	case "install":
		return installSystemdUnit(cfg)
	case "enable-station":
		return enableStationService(cfg.Name)
	default:
		return fmt.Errorf("unknown service subcommand %q\n\n%s", mode, relaydServiceUsage)
	}
}

func parseServiceFlags(args []string) (relaydServiceConfig, error) {
	cfg := defaultServiceConfig()
	for i := 0; i < len(args); i++ {
		a := strings.TrimSpace(args[i])
		if a == "" {
			continue
		}
		switch {
		case a == "--name" && i+1 < len(args):
			cfg.Name = strings.TrimSpace(args[i+1])
			i++
		case strings.HasPrefix(a, "--name="):
			cfg.Name = strings.TrimSpace(strings.TrimPrefix(a, "--name="))
		case a == "--user" && i+1 < len(args):
			cfg.User = strings.TrimSpace(args[i+1])
			i++
		case strings.HasPrefix(a, "--user="):
			cfg.User = strings.TrimSpace(strings.TrimPrefix(a, "--user="))
		case a == "--group" && i+1 < len(args):
			cfg.Group = strings.TrimSpace(args[i+1])
			i++
		case strings.HasPrefix(a, "--group="):
			cfg.Group = strings.TrimSpace(strings.TrimPrefix(a, "--group="))
		case a == "--data-dir" && i+1 < len(args):
			cfg.DataDir = strings.TrimSpace(args[i+1])
			i++
		case strings.HasPrefix(a, "--data-dir="):
			cfg.DataDir = strings.TrimSpace(strings.TrimPrefix(a, "--data-dir="))
		case a == "--addr" && i+1 < len(args):
			cfg.Addr = strings.TrimSpace(args[i+1])
			i++
		case strings.HasPrefix(a, "--addr="):
			cfg.Addr = strings.TrimSpace(strings.TrimPrefix(a, "--addr="))
		case a == "--bin" && i+1 < len(args):
			cfg.BinPath = strings.TrimSpace(args[i+1])
			i++
		case strings.HasPrefix(a, "--bin="):
			cfg.BinPath = strings.TrimSpace(strings.TrimPrefix(a, "--bin="))
		default:
			return cfg, fmt.Errorf("unknown option %q", a)
		}
	}

	if cfg.Name == "" || cfg.User == "" || cfg.Group == "" || cfg.DataDir == "" || cfg.BinPath == "" {
		return cfg, fmt.Errorf("name, user, group, data-dir, and bin must be non-empty")
	}
	return cfg, nil
}

func renderSystemdUnit(cfg relaydServiceConfig) string {
	return fmt.Sprintf(`[Unit]
Description=Relay Agent
After=network-online.target docker.service
Wants=network-online.target

[Service]
Type=simple
User=%s
Group=%s
WorkingDirectory=%s
Environment=RELAY_DATA_DIR=%s
Environment=RELAY_ADDR=%s
ExecStart=%s
Restart=always
RestartSec=2
LimitNOFILE=1048576

[Install]
WantedBy=multi-user.target
`, cfg.User, cfg.Group, cfg.DataDir, cfg.DataDir, cfg.Addr, cfg.BinPath)
}

func installSystemdUnit(cfg relaydServiceConfig) error {
	unitPath := filepath.Join("/etc/systemd/system", cfg.Name+".service")
	if err := os.MkdirAll(cfg.DataDir, 0755); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	if err := os.WriteFile(unitPath, []byte(renderSystemdUnit(cfg)), 0644); err != nil {
		return fmt.Errorf("write unit file %s: %w (run with sudo)", unitPath, err)
	}
	if out, err := exec.Command("systemctl", "daemon-reload").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl daemon-reload failed: %v\n%s", err, string(out))
	}
	if out, err := exec.Command("systemctl", "enable", "--now", cfg.Name).CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl enable --now %s failed: %v\n%s", cfg.Name, err, string(out))
	}
	fmt.Printf("installed and started systemd service: %s\n", cfg.Name)
	fmt.Printf("status: systemctl status %s\n", cfg.Name)
	fmt.Printf("logs  : journalctl -u %s -f\n", cfg.Name)
	return nil
}

func dieService(msg string) {
	fmt.Fprintln(os.Stderr, "error:", msg)
	os.Exit(1)
}

// ---------------------- HTTP Handlers ----------------------

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, 405, "method not allowed")
		return
	}

	stationVersion := ""
	stationPath := ""
	stationErr := ""
	if ver, path, err := stationBinaryVersion(); err == nil {
		stationVersion = ver
		stationPath = path
	} else {
		stationErr = err.Error()
	}

	writeJSON(w, 200, map[string]any{
		"component":           "relayd",
		"version":             relaydVersion,
		"commit":              relaydCommit,
		"build_date":          relaydBuildDate,
		"goos":                runtime.GOOS,
		"goarch":              runtime.GOARCH,
		"station_version":     stationVersion,
		"station_binary":      stationPath,
		"station_version_err": stationErr,
	})
}

func (s *Server) handleDeploys(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		var req DeployRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, 400, "invalid json")
			return
		}
		req.Env = normalizeDeployEnv(string(req.Env))
		req.WorkspaceEnv = normalizeDeployEnv(string(req.WorkspaceEnv))
		req.WorkspaceBranch = strings.TrimSpace(req.WorkspaceBranch)
		req.Source = strings.TrimSpace(req.Source)
		if req.Source == "" {
			req.Source = "git"
		}
		if req.Source == "git" && strings.TrimSpace(req.RepoURL) == "" {
			if st, err := s.getAppState(req.App, req.Env, req.Branch); err == nil && st != nil {
				req.RepoURL = strings.TrimSpace(st.RepoURL)
			}
		}
		if err := validateDeployRequest(req); err != nil {
			httpError(w, 400, err.Error())
			return
		}
		if req.Source == "git" && strings.TrimSpace(req.RepoURL) == "" {
			httpError(w, 400, "repo_url required for git deploys")
			return
		}
		if err := s.validateDeployPublicHosts(r, req.PublicHost, req.PublicHosts); err != nil {
			httpError(w, 400, err.Error())
			return
		}
		if _, ok := s.requireLaneAccess(w, r, req.App, req.Env, "deployer"); !ok {
			return
		}
		req.Variant = strings.ToLower(strings.TrimSpace(req.Variant))
		if err := s.validateDeployExtras(req.App, req.Env, req.Branch, req.Variant, req.VariantWeight, req.Replicas); err != nil {
			httpError(w, 400, err.Error())
			return
		}
		if err := s.ensureBaselineLanes(req.App, req.Branch, req.Env, req.RepoURL, req.Engine); err != nil {
			httpError(w, 500, "failed to seed baseline lanes: "+err.Error())
			return
		}

		deployID := newID()
		logPath := filepath.Join(s.logsDir, deployID+".log")
		deploy := &Deploy{
			ID:        deployID,
			App:       req.App,
			RepoURL:   req.RepoURL,
			Branch:    req.Branch,
			CommitSHA: req.CommitSHA,
			Env:       req.Env,
			Status:    StatusQueued,
			CreatedAt: time.Now(),
			LogPath:   logPath,
		}

		s.mu.Lock()
		s.deploys[deployID] = deploy
		s.mu.Unlock()

		if err := s.saveDeployToDB(deploy, req); err != nil {
			httpError(w, 500, "failed to persist deploy: "+err.Error())
			return
		}
		s.emitDeployNotificationsByID(deployID)

		s.queue <- DeployJob{ID: deployID, Req: req}
		s.broadcastSnapshot()
		writeJSON(w, 201, deploy)

	case http.MethodGet:
		out, err := s.listDeploysFromDB()
		if err != nil {
			httpError(w, 500, err.Error())
			return
		}
		if s.hasUsers() {
			sess := s.validateUserSession(r)
			if sess == nil {
				httpError(w, 401, "unauthorized")
				return
			}
			filtered := make([]*Deploy, 0, len(out))
			for _, deploy := range out {
				if deploy == nil {
					continue
				}
				if roleAtLeast(s.effectiveLaneRole(sess, deploy.App, deploy.Env), "viewer") {
					filtered = append(filtered, deploy)
				}
			}
			out = filtered
		}
		writeJSON(w, 200, out)

	default:
		httpError(w, 405, "method not allowed")
	}
}

func (s *Server) handleDeployByID(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/deploys/")
	if id == "" {
		httpError(w, 400, "missing id")
		return
	}

	d, err := s.getDeployFromDB(id)
	if err != nil {
		httpError(w, 404, "not found")
		return
	}
	if _, ok := s.requireLaneAccess(w, r, d.App, d.Env, "viewer"); !ok {
		return
	}
	writeJSON(w, 200, d)
}

func (s *Server) handleLogsByID(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, 405, "method not allowed")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/logs/")
	if id == "" {
		httpError(w, 400, "missing id")
		return
	}

	d, err := s.getDeployFromDB(id)
	if err != nil {
		s.mu.RLock()
		d = s.deploys[id]
		s.mu.RUnlock()
		if d == nil {
			httpError(w, 404, "not found")
			return
		}
	}

	if _, ok := s.requireLaneAccess(w, r, d.App, d.Env, "viewer"); !ok {
		return
	}

	f, err := os.Open(d.LogPath)
	if err != nil {
		httpError(w, 404, "log not found")
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.Copy(w, f)
}

type RuntimeLogTarget struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Kind      string `json:"kind"`
	Container string `json:"container"`
	Running   bool   `json:"running"`
	Available bool   `json:"available"`
	Live      bool   `json:"live,omitempty"`
	Slot      string `json:"slot,omitempty"`
	Service   string `json:"service,omitempty"`
	Image     string `json:"image,omitempty"`
	Engine    string `json:"engine,omitempty"`
}

type RuntimeLogLaneState struct {
	AppStopped       bool   `json:"app_stopped"`
	AppRunning       bool   `json:"app_running"`
	HasRunningTarget bool   `json:"has_running_target"`
	ActiveSlot       string `json:"active_slot,omitempty"`
	StandbySlot      string `json:"standby_slot,omitempty"`
	OfflineReason    string `json:"offline_reason,omitempty"`
}

func runtimeLogDefaultTarget(targets []RuntimeLogTarget) string {
	for _, target := range targets {
		if target.Kind == "app" && target.Live && target.Running {
			return target.ID
		}
	}
	for _, target := range targets {
		if target.Kind == "app" && target.Running {
			return target.ID
		}
	}
	for _, target := range targets {
		if target.Kind == "app" && target.Live && target.Available {
			return target.ID
		}
	}
	for _, target := range targets {
		if target.Kind == "app" && target.Available {
			return target.ID
		}
	}
	for _, target := range targets {
		if target.Running {
			return target.ID
		}
	}
	for _, target := range targets {
		if target.Available {
			return target.ID
		}
	}
	return ""
}

func runtimeLogTargetStatus(runtime ContainerRuntime, container string) (running bool, available bool) {
	running = runtime.IsRunning(container)
	if running {
		return true, true
	}
	return false, runtime.ContainerExists(container)
}

func runtimeLogOfflineReason(lane RuntimeLogLaneState, target *RuntimeLogTarget) string {
	if target != nil && target.Label != "" && lane.HasRunningTarget {
		return fmt.Sprintf("%s is offline right now. Choose a running target to inspect logs.", target.Label)
	}
	if lane.OfflineReason != "" {
		return lane.OfflineReason
	}
	if target != nil && target.Label != "" {
		return fmt.Sprintf("%s is offline right now.", target.Label)
	}
	return "No running runtime log targets are available for this lane."
}

func runtimeLogDockerError(line string, lane RuntimeLogLaneState, target *RuntimeLogTarget) string {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	if strings.Contains(lower, "no such container") || strings.Contains(lower, "container") && strings.Contains(lower, "not found") {
		return runtimeLogOfflineReason(lane, target)
	}
	if strings.Contains(lower, "is not running") {
		return runtimeLogOfflineReason(lane, target)
	}
	return ""
}

func (s *Server) runtimeLogTargets(app string, env DeployEnv, branch string) ([]RuntimeLogTarget, RuntimeLogLaneState, error) {
	st, err := s.getAppState(app, env, branch)
	if err != nil {
		return nil, RuntimeLogLaneState{}, err
	}
	if firstNonEmptyEngine(st.Engine) == EngineStation {
		return s.stationRuntimeLogTargets(app, env, branch, st)
	}

	activeSlot := s.currentActiveSlotWithRuntime(s.runtime, app, env, branch, st)
	standbySlot := normalizeActiveSlot(st.StandbySlot)

	targets := make([]RuntimeLogTarget, 0, 6)
	seen := map[string]struct{}{}
	add := func(target RuntimeLogTarget) {
		if target.ID == "" || target.Container == "" {
			return
		}
		if _, ok := seen[target.ID]; ok {
			return
		}
		target.Running, target.Available = runtimeLogTargetStatus(s.runtime, target.Container)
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
			Image:     st.CurrentImage,
		})
	}
	if activeSlot != "" {
		for i := 2; i <= s.slotPoolSize(app, env, branch, activeSlot); i++ {
			add(RuntimeLogTarget{
				ID:        fmt.Sprintf("live:r%d", i),
				Label:     fmt.Sprintf("Live app (%s) · replica %d", activeSlot, i),
				Kind:      "app",
				Container: appSlotReplicaName(app, env, branch, activeSlot, i),
				Live:      true,
				Slot:      activeSlot,
				Image:     st.CurrentImage,
			})
		}
	}
	if standbySlot != "" && standbySlot != activeSlot {
		add(RuntimeLogTarget{
			ID:        "standby",
			Label:     fmt.Sprintf("Standby app (%s)", standbySlot),
			Kind:      "app",
			Container: appSlotContainerName(app, env, branch, standbySlot),
			Slot:      standbySlot,
			Image:     st.PreviousImage,
		})
		for i := 2; i <= s.slotPoolSize(app, env, branch, standbySlot); i++ {
			add(RuntimeLogTarget{
				ID:        fmt.Sprintf("standby:r%d", i),
				Label:     fmt.Sprintf("Standby app (%s) · replica %d", standbySlot, i),
				Kind:      "app",
				Container: appSlotReplicaName(app, env, branch, standbySlot, i),
				Slot:      standbySlot,
				Image:     st.PreviousImage,
			})
		}
	}
	if variants, err := s.listLaneVariants(app, env, branch); err == nil {
		for _, v := range variants {
			if v.Status != "running" {
				continue
			}
			for i := 1; i <= max(v.Replicas, 1); i++ {
				label := fmt.Sprintf("Variant %s (%s)", v.Name, formatSplitPercent(v.Weight))
				if v.Replicas > 1 {
					label += fmt.Sprintf(" · replica %d", i)
				}
				add(RuntimeLogTarget{
					ID:        fmt.Sprintf("variant:%s:r%d", v.Name, i),
					Label:     label,
					Kind:      "app",
					Container: variantReplicaName(app, env, branch, v.Name, v.Generation, i),
					Image:     v.Image,
				})
			}
		}
	}
	for _, slot := range []string{"blue", "green"} {
		if slot == activeSlot || slot == standbySlot {
			continue
		}
		name := appSlotContainerName(app, env, branch, slot)
		if s.runtime.ContainerExists(name) {
			add(RuntimeLogTarget{
				ID:        "slot:" + slot,
				Label:     fmt.Sprintf("App slot (%s)", slot),
				Kind:      "app",
				Container: name,
				Slot:      slot,
				Image:     st.CurrentImage,
			})
		}
	}

	add(RuntimeLogTarget{
		ID:        "proxy",
		Label:     "Edge proxy",
		Kind:      "proxy",
		Container: appBaseContainerName(app, env, branch),
		Image:     getenv("RELAY_NGINX_IMAGE", "nginx:alpine"),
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
			if strings.EqualFold(svc.Type, serviceTypeRelayDB) {
				add(RuntimeLogTarget{
					ID:        "service:" + svc.Name + ":pool",
					Label:     fmt.Sprintf("RelayDB pool: %s", svc.Name),
					Kind:      "service",
					Container: relayDBPoolContainerName(svc.Container),
					Service:   svc.Name,
					Image:     getenv("RELAY_PGBOUNCER_IMAGE", defaultPgBouncerImage),
				})
			}
		}
	}

	lane := RuntimeLogLaneState{
		AppStopped:  st.Stopped,
		ActiveSlot:  activeSlot,
		StandbySlot: standbySlot,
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
		lane.OfflineReason = fmt.Sprintf("Relay cannot find a running container for the live %s app slot.", activeSlot)
	case !lane.AppRunning:
		lane.OfflineReason = "Relay cannot find a running app container for this lane."
	case !lane.HasRunningTarget:
		lane.OfflineReason = "No runtime containers are currently running for this lane."
	}

	return targets, lane, nil
}

func (s *Server) resolveRuntimeLogTarget(app string, env DeployEnv, branch string, id string) (*RuntimeLogTarget, []RuntimeLogTarget, RuntimeLogLaneState, error) {
	targets, lane, err := s.runtimeLogTargets(app, env, branch)
	if err != nil {
		return nil, nil, RuntimeLogLaneState{}, err
	}
	if len(targets) == 0 {
		return nil, nil, lane, fmt.Errorf("no runtime log targets available")
	}
	if strings.TrimSpace(id) == "" {
		id = runtimeLogDefaultTarget(targets)
		if id == "" {
			return nil, targets, lane, errors.New(runtimeLogOfflineReason(lane, nil))
		}
	}
	for _, target := range targets {
		if target.ID == id {
			t := target
			if !t.Available {
				return &t, targets, lane, errors.New(runtimeLogOfflineReason(lane, &t))
			}
			return &t, targets, lane, nil
		}
	}
	return nil, targets, lane, fmt.Errorf("runtime log target %q not found", id)
}

func writeSSEFrame(w io.Writer, flusher http.Flusher, eventName string, payload string) {
	if eventName != "" {
		_, _ = fmt.Fprintf(w, "event: %s\n", eventName)
	}
	for _, line := range strings.Split(payload, "\n") {
		_, _ = fmt.Fprintf(w, "data: %s\n", line)
	}
	_, _ = fmt.Fprint(w, "\n")
	flusher.Flush()
}

func (s *Server) handleRuntimeLogTargets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, 405, "method not allowed")
		return
	}

	app := strings.TrimSpace(r.URL.Query().Get("app"))
	branch := strings.TrimSpace(r.URL.Query().Get("branch"))
	env := DeployEnv(strings.TrimSpace(r.URL.Query().Get("env")))
	if app == "" || branch == "" || env == "" {
		httpError(w, 400, "app, env, and branch are required")
		return
	}
	if _, ok := s.requireLaneAccess(w, r, app, normalizeDeployEnv(string(env)), "viewer"); !ok {
		return
	}

	targets, lane, err := s.runtimeLogTargets(app, env, branch)
	if err != nil {
		httpError(w, 404, err.Error())
		return
	}

	writeJSON(w, 200, map[string]any{
		"targets":        targets,
		"default_target": runtimeLogDefaultTarget(targets),
		"lane":           lane,
	})
}

func (s *Server) handleRuntimeLogStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, 405, "method not allowed")
		return
	}

	app := strings.TrimSpace(r.URL.Query().Get("app"))
	branch := strings.TrimSpace(r.URL.Query().Get("branch"))
	env := DeployEnv(strings.TrimSpace(r.URL.Query().Get("env")))
	targetID := strings.TrimSpace(r.URL.Query().Get("target"))
	if app == "" || branch == "" || env == "" {
		httpError(w, 400, "app, env, and branch are required")
		return
	}

	selected, _, lane, err := s.resolveRuntimeLogTarget(app, env, branch, targetID)
	if err != nil {
		lowerErr := strings.ToLower(err.Error())
		status := 404
		if strings.Contains(lowerErr, "offline") || strings.Contains(lowerErr, "currently off") || strings.Contains(lowerErr, "no running") || strings.Contains(lowerErr, "cannot find a running") {
			status = 409
		}
		httpError(w, status, err.Error())
		return
	}
	runtime := s.runtimeForEngine(selected.Engine)
	if !selected.Available || !runtime.ContainerExists(selected.Container) {
		httpError(w, 409, runtimeLogOfflineReason(lane, selected))
		return
	}

	tail := 200
	if raw := strings.TrimSpace(r.URL.Query().Get("tail")); raw != "" {
		if parsed, parseErr := strconv.Atoi(raw); parseErr == nil {
			if parsed < 0 {
				tail = 0
			} else if parsed > 2000 {
				tail = 2000
			} else {
				tail = parsed
			}
		}
	}

	since := strings.TrimSpace(r.URL.Query().Get("since"))
	ctx := r.Context()
	pr, logErr := runtime.LogStream(ctx, selected.Container, tail, since)
	if logErr != nil {
		httpError(w, 500, "cannot start log stream: "+logErr.Error())
		return
	}
	defer pr.Close()

	flusher, ok := w.(http.Flusher)
	if !ok {
		httpError(w, 500, "streaming unsupported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	targetJSON, _ := json.Marshal(selected)
	writeSSEFrame(w, flusher, "runtime-target", string(targetJSON))

	heartbeat := time.NewTicker(10 * time.Second)
	defer heartbeat.Stop()

	lines := make(chan string, 64)
	scanErrs := make(chan error, 1)
	streamErr := ""
	go func() {
		scanner := bufio.NewScanner(pr)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
		close(lines)
		scanErrs <- scanner.Err()
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-heartbeat.C:
			_, _ = fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case line, ok := <-lines:
			if ok {
				if streamErr == "" {
					streamErr = runtimeLogDockerError(line, lane, selected)
				}
				if streamErr != "" {
					continue
				}
				writeSSEFrame(w, flusher, "", line)
				continue
			}
			scanErr := <-scanErrs
			status := map[string]any{"status": "complete", "target": selected.ID}
			if streamErr != "" {
				status["status"] = "error"
				status["error"] = streamErr
			} else if scanErr != nil {
				status["status"] = "error"
				status["error"] = scanErr.Error()
			}
			payload, _ := json.Marshal(status)
			writeSSEFrame(w, flusher, "runtime-status", string(payload))
			return
		}
	}
}

// ── SSE event broadcaster ─────────────────────────────────────────────────────

func (s *Server) subscribeEvents() chan []byte {
	ch := make(chan []byte, 32)
	s.eventsMu.Lock()
	s.eventsChans[ch] = struct{}{}
	s.eventsMu.Unlock()
	return ch
}

func (s *Server) unsubscribeEvents(ch chan []byte) {
	s.eventsMu.Lock()
	delete(s.eventsChans, ch)
	s.eventsMu.Unlock()
}

func (s *Server) broadcastEvent(eventType string, payload []byte) {
	msg := make([]byte, 0, len(eventType)+len(payload)+16)
	msg = append(msg, "event: "...)
	msg = append(msg, eventType...)
	msg = append(msg, "\ndata: "...)
	msg = append(msg, payload...)
	msg = append(msg, '\n', '\n')
	s.eventsMu.RLock()
	for ch := range s.eventsChans {
		select {
		case ch <- msg:
		default: // slow client — drop frame, do not block
		}
	}
	s.eventsMu.RUnlock()
}

// broadcastSnapshot builds the current projects+deploys snapshot in a goroutine
// and fans it out as an "update" SSE event to all connected dashboard clients.
func (s *Server) broadcastSnapshot() {
	go func() {
		s.broadcastEvent("update", []byte(`{}`))
	}()
}

func (s *Server) buildSnapshotJSONForSession(sess *UserSession) ([]byte, error) {
	rows, err := s.db.Query(
		`SELECT app, env, branch, COALESCE(engine,''), mode, host_port, COALESCE(host_port_explicit,0), service_port, public_host, COALESCE(public_hosts,''), COALESCE(active_slot,''), COALESCE(standby_slot,''), COALESCE(drain_until,0), COALESCE(traffic_mode,''), COALESCE(access_policy,''), COALESCE(ip_allowlist,''), COALESCE(expires_at,0), COALESCE(webhook_secret,''), COALESCE(notification_webhooks,''), COALESCE(traffic_split_percent,100), COALESCE(rollout_min_requests,25), COALESCE(rollout_error_percent,5), COALESCE(rollout_assess_seconds,300), COALESCE(rollout_started_at,0), COALESCE(rollout_deploy_id,''), COALESCE(rollout_status,''), repo_url, COALESCE(stopped,0)
		FROM app_state ORDER BY app, env, branch`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type snapEnv struct {
		App                  string   `json:"app"`
		Env                  string   `json:"env"`
		Branch               string   `json:"branch"`
		Engine               string   `json:"engine,omitempty"`
		Mode                 string   `json:"mode"`
		HostPort             int      `json:"host_port"`
		HostPortExplicit     bool     `json:"host_port_explicit,omitempty"`
		ServicePort          int      `json:"service_port"`
		PublicHost           string   `json:"public_host"`
		PublicHosts          []string `json:"public_hosts,omitempty"`
		ActiveSlot           string   `json:"active_slot,omitempty"`
		StandbySlot          string   `json:"standby_slot,omitempty"`
		DrainUntil           int64    `json:"drain_until,omitempty"`
		TrafficMode          string   `json:"traffic_mode,omitempty"`
		AccessPolicy         string   `json:"access_policy,omitempty"`
		IPAllowlist          string   `json:"ip_allowlist,omitempty"`
		ExpiresAt            int64    `json:"expires_at,omitempty"`
		WebhookSecret        string   `json:"webhook_secret,omitempty"`
		NotificationWebhooks string   `json:"notification_webhooks,omitempty"`
		TrafficSplitPercent  int      `json:"traffic_split_percent,omitempty"`
		RolloutMinRequests   int      `json:"rollout_min_requests,omitempty"`
		RolloutErrorPercent  float64  `json:"rollout_error_percent,omitempty"`
		RolloutAssessSeconds int      `json:"rollout_assess_seconds,omitempty"`
		RolloutStartedAt     int64    `json:"rollout_started_at,omitempty"`
		RolloutDeployID      string   `json:"rollout_deploy_id,omitempty"`
		RolloutStatus        string   `json:"rollout_status,omitempty"`
		RepoURL              string   `json:"repo_url"`
		Stopped              bool     `json:"stopped,omitempty"`
		Running              bool     `json:"running"`
		AccessRole           string   `json:"access_role,omitempty"`
	}
	type snapProject struct {
		Name     string           `json:"name"`
		Envs     []snapEnv        `json:"envs"`
		Services []ProjectService `json:"services"`
	}

	byApp := map[string]*snapProject{}
	var lanes []snapEnv
	for rows.Next() {
		var pe snapEnv
		var publicHostsRaw string
		if err := rows.Scan(&pe.App, &pe.Env, &pe.Branch, &pe.Engine, &pe.Mode,
			&pe.HostPort, &pe.HostPortExplicit, &pe.ServicePort, &pe.PublicHost, &publicHostsRaw, &pe.ActiveSlot, &pe.StandbySlot, &pe.DrainUntil, &pe.TrafficMode, &pe.AccessPolicy, &pe.IPAllowlist, &pe.ExpiresAt, &pe.WebhookSecret, &pe.NotificationWebhooks, &pe.TrafficSplitPercent, &pe.RolloutMinRequests, &pe.RolloutErrorPercent, &pe.RolloutAssessSeconds, &pe.RolloutStartedAt, &pe.RolloutDeployID, &pe.RolloutStatus, &pe.RepoURL, &pe.Stopped); err != nil {
			continue
		}
		pe.PublicHosts = parsePublicHosts(publicHostsRaw)
		lanes = append(lanes, pe)
	}
	// Close the rows before any other query. A query inside this loop needs a
	// second connection, and once every connection waits for one, they all hang.
	rows.Close()
	for _, pe := range lanes {
		pe.PublicHost, pe.PublicHosts = canonicalizePublicHosts(pe.PublicHost, pe.PublicHosts)
		pe.Engine = firstNonEmptyEngine(pe.Engine)
		pe.TrafficMode = firstNonEmpty(normalizeTrafficMode(pe.TrafficMode), s.lanePolicy(DeployEnv(pe.Env)).DefaultTrafficMode)
		pe.AccessPolicy = firstNonEmpty(normalizeAccessPolicy(pe.AccessPolicy), s.lanePolicy(DeployEnv(pe.Env)).DefaultAccessPolicy)
		pe.Running = s.appLaneRunning(pe.App, DeployEnv(pe.Env), pe.Branch)
		pe.AccessRole = "owner"
		if _, ok := byApp[pe.App]; !ok {
			byApp[pe.App] = &snapProject{Name: pe.App, Envs: []snapEnv{}, Services: []ProjectService{}}
		}
		byApp[pe.App].Envs = append(byApp[pe.App].Envs, pe)
	}

	for _, proj := range byApp {
		svcs, _ := s.db.Query(
			`SELECT project, name, type, branch, env, container, network, volume, env_key, env_val, COALESCE(image,''), COALESCE(port,0), COALESCE(host_port,0), COALESCE(spec_hash,'')
			FROM project_services WHERE project=?`, proj.Name,
		)
		if svcs != nil {
			for svcs.Next() {
				var ps ProjectService
				_ = svcs.Scan(&ps.Project, &ps.Name, &ps.Type, &ps.Branch, &ps.Env,
					&ps.Container, &ps.Network, &ps.Volume, &ps.EnvKey, &ps.EnvVal, &ps.Image, &ps.Port, &ps.HostPort, &ps.SpecHash)
				proj.Services = append(proj.Services, ps)
			}
			svcs.Close()
		}
	}

	projects := make([]*snapProject, 0, len(byApp))
	for _, v := range byApp {
		if sess != nil {
			filteredEnvs := make([]snapEnv, 0, len(v.Envs))
			for _, env := range v.Envs {
				role := s.effectiveLaneRole(sess, v.Name, DeployEnv(env.Env))
				if !roleAtLeast(role, "viewer") {
					continue
				}
				env.AccessRole = role
				filteredEnvs = append(filteredEnvs, env)
			}
			filteredServices := make([]ProjectService, 0, len(v.Services))
			for _, svc := range v.Services {
				if roleAtLeast(s.effectiveLaneRole(sess, v.Name, DeployEnv(svc.Env)), "viewer") {
					filteredServices = append(filteredServices, svc)
				}
			}
			v.Envs = filteredEnvs
			v.Services = filteredServices
			if len(v.Envs) == 0 && len(v.Services) == 0 {
				continue
			}
		}
		projects = append(projects, v)
	}

	deploys, err := s.listDeploysFromDB()
	if err != nil {
		return nil, err
	}
	if sess != nil {
		filtered := make([]*Deploy, 0, len(deploys))
		for _, deploy := range deploys {
			if deploy == nil {
				continue
			}
			if roleAtLeast(s.effectiveLaneRole(sess, deploy.App, deploy.Env), "viewer") {
				filtered = append(filtered, deploy)
			}
		}
		deploys = filtered
	}

	return json.Marshal(struct {
		Projects interface{} `json:"projects"`
		Deploys  interface{} `json:"deploys"`
	}{Projects: projects, Deploys: deploys})
}

// handleEvents streams project/deploy state updates to the dashboard via SSE.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, 405, "method not allowed")
		return
	}
	var sess *UserSession
	if s.hasUsers() {
		sess = s.validateUserSession(r)
		if sess == nil {
			httpError(w, 401, "unauthorized")
			return
		}
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		httpError(w, 500, "streaming unsupported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	if snap, err := s.buildSnapshotJSONForSession(sess); err == nil {
		fmt.Fprintf(w, "event: snapshot\ndata: %s\n\n", snap)
		flusher.Flush()
	}

	ch := s.subscribeEvents()
	defer s.unsubscribeEvents(ch)

	heartbeat := time.NewTicker(25 * time.Second)
	defer heartbeat.Stop()
	ctx := r.Context()

	for {
		select {
		case <-ctx.Done():
			return
		case <-heartbeat.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case msg, ok := <-ch:
			if !ok {
				return
			}
			if strings.HasPrefix(string(msg), "event: update") {
				if snap, err := s.buildSnapshotJSONForSession(sess); err == nil {
					fmt.Fprintf(w, "event: update\ndata: %s\n\n", snap)
					flusher.Flush()
				}
				continue
			}
			_, _ = w.Write(msg)
			flusher.Flush()
		}
	}
}

func (s *Server) handleLogsStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, 405, "method not allowed")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/logs/stream/")
	if id == "" {
		httpError(w, 400, "missing id")
		return
	}

	s.mu.RLock()
	d := s.deploys[id]
	s.mu.RUnlock()
	if d == nil {
		if dbd, err := s.getDeployFromDB(id); err == nil {
			d = dbd
		}
	}
	if d == nil {
		httpError(w, 404, "not found")
		return
	}
	if _, ok := s.requireLaneAccess(w, r, d.App, d.Env, "viewer"); !ok {
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		httpError(w, 500, "streaming unsupported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	from := int64(0)
	if q := r.URL.Query().Get("from"); q != "" {
		if v, err := strconv.ParseInt(q, 10, 64); err == nil && v >= 0 {
			from = v
		}
	}

	heartbeat := time.NewTicker(10 * time.Second)
	defer heartbeat.Stop()

	ctx := r.Context()

	var f *os.File
	var err error
	for start := time.Now(); ; {
		select {
		case <-ctx.Done():
			return
		default:
		}
		f, err = os.Open(d.LogPath)
		if err == nil {
			break
		}
		if time.Since(start) > 30*time.Second {
			httpError(w, 404, "log not found")
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	defer f.Close()

	_, _ = f.Seek(from, io.SeekStart)
	br := bufio.NewReaderSize(f, 64*1024)
	terminalEOFs := 0

	fmt.Fprint(w, ": stream connected\n\n")
	flusher.Flush()

	for {
		select {
		case <-ctx.Done():
			return
		case <-heartbeat.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		default:
		}

		line, readErr := br.ReadString('\n')
		if len(line) > 0 {
			terminalEOFs = 0
			rawLen := int64(len(line))
			trimmed := strings.TrimRight(line, "\r\n")
			if trimmed != "" {
				fmt.Fprintf(w, "data: %s\n\n", trimmed)
				flusher.Flush()
			}
			from += rawLen
		}

		if readErr != nil {
			if readErr == io.EOF {
				latest := d
				if dbd, err := s.getDeployFromDB(id); err == nil && dbd != nil {
					latest = dbd
					d = dbd
				}
				if isTerminalDeployStatus(latest.Status) {
					terminalEOFs++
					if terminalEOFs >= 4 {
						fmt.Fprintf(w, "event: deploy-status\ndata: {\"status\":\"%s\"}\n\n", latest.Status)
						flusher.Flush()
						return
					}
				}
				time.Sleep(250 * time.Millisecond)
				continue
			}
			return
		}
	}
}

func isTerminalDeployStatus(status DeployStatus) bool {
	return status == StatusSuccess || status == StatusFailed
}

func (s *Server) pruneAppImages(app string, env DeployEnv, branch string, keep ...string) error {
	repo := fmt.Sprintf("relay/%s", safe(app))
	tagPrefix := fmt.Sprintf("%s-%s-", safe(string(env)), safe(branch))
	keepSet := map[string]struct{}{}
	// A running production variant's build lives in the same repo/tag space;
	// force-removing it would break the variant's next restart or promotion.
	keep = append(keep, s.variantImages(app, env, branch)...)
	for _, img := range keep {
		img = strings.TrimSpace(img)
		if img == "" {
			continue
		}
		keepSet[img] = struct{}{}
	}

	images, err := s.runtime.ListImages(repo)
	if err != nil {
		return fmt.Errorf("list app images failed: %v", err)
	}

	for _, img := range images {
		if _, ok := keepSet[img]; ok {
			continue
		}
		if !strings.HasPrefix(img, repo+":") {
			continue
		}
		tag := strings.TrimPrefix(img, repo+":")
		// The rest must be a deploy ID: "main-" also begins "main-v2-<id>".
		if id, ok := strings.CutPrefix(tag, tagPrefix); !ok || strings.Contains(id, "-") {
			continue
		}
		s.runtime.RemoveImage(img)
	}
	return nil
}

func (s *Server) handleSyncStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, 405, "method not allowed")
		return
	}
	var req SyncStartRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, 400, "invalid json")
		return
	}
	req.Env = normalizeDeployEnv(string(req.Env))
	if !validDeployTarget(req.App, req.Env, req.Branch) {
		httpError(w, 400, "app, branch, env required")
		return
	}
	if _, ok := s.requireLaneAccess(w, r, req.App, req.Env, "deployer"); !ok {
		return
	}

	// Workspace conflict check: if the caller has a known base version, verify
	// it still matches the server's current workspace. A mismatch means someone
	// else deployed in between and the caller needs to run "relay pull" first.
	if req.BaseVersion != "" {
		if st, err := s.getAppState(req.App, req.Env, req.Branch); err == nil && st != nil && st.RepoHash != "" {
			if req.BaseVersion != st.RepoHash {
				// If the caller has changed its local workspace since the last saved
				// base version, treat the local tree as the source of truth and allow
				// the sync to proceed without forcing a separate retry.
				if !req.LocalChanged {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error":          "workspace behind server",
						"server_version": st.RepoHash,
						"hint":           "run: relay pull",
					})
					return
				}
			}
		}
	}

	// Capture current workspace version to return to client (before this deploy).
	wsVersion := ""
	if st, err := s.getAppState(req.App, req.Env, req.Branch); err == nil && st != nil {
		wsVersion = st.RepoHash
	}

	sessionID := newID()
	workspace := filepath.Join(s.workspacesDir, fmt.Sprintf("%s__%s__%s", safe(req.App), safe(string(req.Env)), safe(req.Branch)))
	repoDir := filepath.Join(workspace, "repo")
	stagingDir := filepath.Join(workspace, "staging", sessionID)

	mustMkdir(repoDir)
	mustMkdir(stagingDir)

	maxBytes := s.maxUploadBytes()

	sess := &SyncSession{
		ID:            sessionID,
		App:           req.App,
		Branch:        req.Branch,
		Env:           req.Env,
		RepoDir:       repoDir,
		StagingDir:    stagingDir,
		CreatedAt:     time.Now(),
		DeleteList:    []string{},
		UploadedBytes: 0,
		MaxBytes:      maxBytes,
	}

	s.syncMu.Lock()
	s.syncSessions[sessionID] = sess
	s.syncMu.Unlock()

	_ = s.saveSessionToDB(sess)
	writeJSON(w, 200, SyncStartResponse{SessionID: sessionID, WorkspaceVersion: wsVersion})
}

func isIgnoredWorkspaceEnvPath(rel string) bool {
	rel = filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(rel), "./"))
	if rel == "" {
		return false
	}
	base := strings.ToLower(strings.TrimSpace(path.Base(rel)))
	if base == ".env" {
		return true
	}
	if !strings.HasPrefix(base, ".env.") {
		return false
	}
	suffix := strings.TrimPrefix(base, ".env.")
	if suffix == "" {
		return true
	}
	switch suffix {
	case "example", "sample", "template", "defaults":
		return false
	}
	if strings.HasSuffix(suffix, ".example") || strings.HasSuffix(suffix, ".sample") || strings.HasSuffix(suffix, ".template") {
		return false
	}
	return true
}

func (s *Server) handleSyncPlan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, 405, "method not allowed")
		return
	}
	sessionID := strings.TrimPrefix(r.URL.Path, "/api/sync/plan/")
	sess := s.getSession(sessionID)
	if sess == nil {
		httpError(w, 404, "session not found")
		return
	}

	var req SyncPlanRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, 400, "invalid json")
		return
	}

	client := map[string]ManifestFile{}
	for _, f := range req.Files {
		if f.Path == "" {
			continue
		}
		p := filepath.ToSlash(strings.TrimPrefix(f.Path, "./"))
		if isIgnoredWorkspaceEnvPath(p) {
			continue
		}
		client[p] = f
	}
	sess.uploadMu.Lock()
	sess.Manifest = client
	sess.uploadMu.Unlock()

	serverPaths := map[string]bool{}
	need := make([]string, 0)
	deleteList := make([]string, 0)

	syncIgnoreTop := map[string]bool{
		"node_modules": true,
		".git":         true,
		".next":        true,
		"dist":         true,
		".turbo":       true,
		"coverage":     true,
		".relay":       true,
		"cache":        true,
		"bin":          true,
		"obj":          true,
		"target":       true,
	}

	_ = filepath.Walk(sess.RepoDir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(sess.RepoDir, p)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}

		parts := strings.Split(rel, "/")
		if len(parts) > 0 && syncIgnoreTop[parts[0]] {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if info.IsDir() {
			return nil
		}
		serverPaths[rel] = true

		cf, ok := client[rel]
		if !ok {
			deleteList = append(deleteList, rel)
			return nil
		}

		serverSize := info.Size()
		serverMtime := info.ModTime().UnixMilli()

		// The CLI preserves normalized mtimes when uploading. Most deploys can
		// therefore diff via metadata alone instead of rereading and hashing the
		// entire server workspace on every push.
		if cf.Size == serverSize && cf.Mtime == serverMtime {
			return nil
		}

		algo := strings.ToLower(strings.TrimSpace(cf.HashAlgo))
		expected := strings.TrimSpace(cf.Hash)
		if expected == "" {
			algo = "sha256"
			expected = cf.Sha256
		}

		if expected != "" {
			sh, err := fileHashByAlgo(p, algo)
			if err != nil || sh != expected {
				need = append(need, rel)
			}
			return nil
		}

		need = append(need, rel)
		return nil
	})

	for rel := range client {
		if !serverPaths[rel] {
			need = append(need, rel)
		}
	}

	sort.Strings(need)
	sort.Strings(deleteList)
	writeJSON(w, 200, SyncPlanResponse{Need: need, Delete: deleteList})
}

func (s *Server) handleSyncUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		httpError(w, 405, "method not allowed")
		return
	}
	sessionID := strings.TrimPrefix(r.URL.Path, "/api/sync/upload/")
	sess := s.getSession(sessionID)
	if sess == nil {
		httpError(w, 404, "session not found")
		return
	}

	rel := r.URL.Query().Get("path")
	if rel == "" {
		httpError(w, 400, "missing path")
		return
	}
	rel = filepath.ToSlash(strings.TrimPrefix(rel, "./"))
	if !isSafeRelPath(rel) {
		httpError(w, 400, "invalid path")
		return
	}
	if isIgnoredWorkspaceEnvPath(rel) {
		httpError(w, 400, "environment files are ignored during workspace sync; add variables in admin secrets")
		return
	}

	sess.uploadMu.Lock()
	defer sess.uploadMu.Unlock()

	remaining := sess.MaxBytes - sess.UploadedBytes
	if remaining <= 0 {
		httpError(w, 413, "session upload quota exceeded")
		return
	}
	if r.ContentLength > 0 {
		if r.ContentLength > remaining {
			httpError(w, 413, "upload exceeds session remaining quota")
			return
		}
	} else {
		r.Body = http.MaxBytesReader(w, r.Body, remaining)
	}

	dst := filepath.Join(sess.StagingDir, filepath.FromSlash(rel))
	mustMkdir(filepath.Dir(dst))

	f, err := os.Create(dst)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	defer f.Close()

	n, err := io.Copy(f, r.Body)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}

	sess.UploadedBytes += n
	if meta, ok := sess.Manifest[rel]; ok && meta.Mtime > 0 {
		mtime := time.UnixMilli(meta.Mtime)
		_ = os.Chtimes(dst, mtime, mtime)
	}
	if err := s.saveSessionToDB(sess); err != nil {
		fmt.Fprintf(os.Stderr, "saveSessionToDB %s: %v\n", sess.ID, err)
	}

	writeJSON(w, 200, map[string]string{"ok": "true"})
}

func (s *Server) handleSyncBundle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		httpError(w, 405, "method not allowed")
		return
	}
	sessionID := strings.TrimPrefix(r.URL.Path, "/api/sync/bundle/")
	sess := s.getSession(sessionID)
	if sess == nil {
		httpError(w, 404, "session not found")
		return
	}

	sess.uploadMu.Lock()
	defer sess.uploadMu.Unlock()

	remaining := sess.MaxBytes - sess.UploadedBytes
	if remaining <= 0 {
		httpError(w, 413, "session upload quota exceeded")
		return
	}
	if r.ContentLength > 0 {
		if r.ContentLength > remaining {
			httpError(w, 413, "bundle exceeds session remaining quota")
			return
		}
	}

	// Limit compressed bytes as well as extracted bytes. gzip lets the Node
	// CLI stream one constant-memory bundle using built-in primitives; zstd
	// remains supported for compatibility.
	limited := http.MaxBytesReader(w, r.Body, remaining)
	var decoded io.Reader
	var closeDecoder func()
	switch strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding"))) {
	case "gzip":
		dec, err := gzip.NewReader(limited)
		if err != nil {
			httpError(w, 400, "invalid gzip stream")
			return
		}
		decoded = dec
		closeDecoder = func() { _ = dec.Close() }
	case "", "zstd":
		dec, err := zstd.NewReader(limited)
		if err != nil {
			httpError(w, 400, "invalid zstd stream")
			return
		}
		decoded = dec
		closeDecoder = dec.Close
	default:
		httpError(w, http.StatusUnsupportedMediaType, "bundle content encoding must be gzip or zstd")
		return
	}
	defer closeDecoder()

	tr := tar.NewReader(decoded)
	totalWritten := int64(0)
	count := 0

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			httpError(w, 400, "invalid tar stream")
			return
		}

		name := filepath.ToSlash(strings.TrimPrefix(hdr.Name, "./"))
		if name == "" || !isSafeRelPath(name) {
			httpError(w, 400, "invalid path in bundle")
			return
		}
		if hdr.Size < 0 || hdr.Size > (remaining-totalWritten) {
			httpError(w, 413, "bundle entry exceeds session remaining quota")
			return
		}
		if isIgnoredWorkspaceEnvPath(name) {
			wn, err := io.Copy(io.Discard, tr)
			if err != nil {
				httpError(w, 400, "invalid bundle entry")
				return
			}
			totalWritten += wn
			if totalWritten > remaining {
				httpError(w, 413, "bundle exceeds session remaining quota")
				return
			}
			continue
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			mustMkdir(filepath.Join(sess.StagingDir, filepath.FromSlash(name)))
			continue
		case tar.TypeReg:
		default:
			continue
		}

		dst := filepath.Join(sess.StagingDir, filepath.FromSlash(name))
		mustMkdir(filepath.Dir(dst))

		f, err := os.Create(dst)
		if err != nil {
			httpError(w, 500, err.Error())
			return
		}
		wn, err := io.Copy(f, tr)
		_ = f.Close()
		if err != nil {
			if strings.Contains(err.Error(), "http: request body too large") {
				httpError(w, 413, "upload exceeds session remaining quota")
				return
			}
			httpError(w, 500, err.Error())
			return
		}
		totalWritten += wn
		if !hdr.ModTime.IsZero() {
			_ = os.Chtimes(dst, hdr.ModTime, hdr.ModTime)
		}
		if totalWritten > remaining {
			httpError(w, 413, "bundle exceeds session remaining quota")
			return
		}
		count++
	}

	sess.UploadedBytes += totalWritten
	_ = s.saveSessionToDB(sess)

	writeJSON(w, 200, map[string]any{"ok": true, "files": count, "bytes": totalWritten})
}

func (s *Server) handleSyncDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, 405, "method not allowed")
		return
	}
	sessionID := strings.TrimPrefix(r.URL.Path, "/api/sync/delete/")
	sess := s.getSession(sessionID)
	if sess == nil {
		httpError(w, 404, "session not found")
		return
	}

	var req SyncDeleteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, 400, "invalid json")
		return
	}

	paths := make([]string, 0, len(req.Paths))
	for _, p := range req.Paths {
		p = filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(p), "./"))
		if p == "" || !isSafeRelPath(p) {
			continue
		}
		paths = append(paths, p)
	}

	if len(paths) == 0 {
		writeJSON(w, 200, map[string]string{"ok": "true"})
		return
	}

	s.syncMu.Lock()
	sess.DeleteList = append(sess.DeleteList, paths...)
	_ = s.saveSessionToDB(sess)
	s.syncMu.Unlock()

	writeJSON(w, 200, map[string]string{"ok": "true"})
}

func (s *Server) handleSyncFinish(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, 405, "method not allowed")
		return
	}
	sessionID := strings.TrimPrefix(r.URL.Path, "/api/sync/finish/")
	sess := s.getSession(sessionID)
	if sess == nil {
		httpError(w, 404, "session not found")
		return
	}

	if err := applySyncUpdates(sess); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	// Snapshot the workspace fingerprint now (after files are applied, before
	// the async build starts) so we can return it to the client.
	newWorkspaceVersion := repoFingerprint(sess.RepoDir)

	var body struct {
		Mode              string `json:"mode"`
		HostPort          int    `json:"host_port"`
		ServicePort       int    `json:"service_port"`
		PublicHost        string `json:"public_host"`
		Source            string `json:"source"`
		InstallCmd        string `json:"install_cmd"`
		BuildCmd          string `json:"build_cmd"`
		StartCmd          string `json:"start_cmd"`
		Engine            string `json:"engine,omitempty"`
		ForceDrain        bool   `json:"force_drain,omitempty"`
		SwitchMode        bool   `json:"switch_mode,omitempty"`
		RequireCompanions bool   `json:"require_companions,omitempty"`

		Variant            string   `json:"variant,omitempty"`
		VariantWeight      *float64 `json:"variant_weight,omitempty"`
		VariantDescription string   `json:"variant_description,omitempty"`
		Replicas           int      `json:"replicas,omitempty"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if err := s.validateDeployExtras(sess.App, sess.Env, sess.Branch, body.Variant, body.VariantWeight, body.Replicas); err != nil {
		httpError(w, 400, err.Error())
		return
	}
	if err := s.validateDeployPublicHosts(r, body.PublicHost, nil); err != nil {
		httpError(w, 400, err.Error())
		return
	}

	// Keep an omitted engine unset so runDeploy can use the existing lane.
	// Persist the new selection only after a successful rollout.
	if strings.TrimSpace(body.Engine) != "" {
		body.Engine = normalizeEngine(body.Engine)
		if body.Engine == "" {
			httpError(w, 400, "unsupported engine")
			return
		}
	}

	// Capture who triggered this deploy from the authenticated session.
	deployedBy := ""
	if userSess := s.validateUserSession(r); userSess != nil {
		deployedBy = userSess.Username
	}

	deployID := newID()
	logPath := filepath.Join(s.logsDir, deployID+".log")
	buildNum := s.nextBuildNumber(sess.App)
	deploy := &Deploy{
		ID:          deployID,
		App:         sess.App,
		RepoURL:     "",
		Branch:      sess.Branch,
		Env:         sess.Env,
		Status:      StatusQueued,
		CreatedAt:   time.Now(),
		LogPath:     logPath,
		BuildNumber: buildNum,
		DeployedBy:  deployedBy,
	}

	mode := strings.ToLower(strings.TrimSpace(body.Mode))
	if mode != "" && mode != "port" && mode != "traefik" && !directMode(mode) {
		httpError(w, 400, "unsupported deploy mode")
		return
	}

	source := strings.TrimSpace(body.Source)
	if source == "" {
		source = "sync"
	}

	req := DeployRequest{
		App:               sess.App,
		RepoURL:           "",
		Branch:            sess.Branch,
		Env:               sess.Env,
		Source:            source,
		Mode:              mode,
		HostPort:          body.HostPort,
		HostPortExplicit:  body.HostPort > 0,
		ServicePort:       body.ServicePort,
		PublicHost:        strings.TrimSpace(body.PublicHost),
		InstallCmd:        body.InstallCmd,
		BuildCmd:          body.BuildCmd,
		StartCmd:          body.StartCmd,
		Engine:            strings.TrimSpace(body.Engine),
		DeployedBy:        deployedBy,
		ForceDrain:        body.ForceDrain,
		SwitchMode:        body.SwitchMode,
		RequireCompanions: body.RequireCompanions,

		Variant:            strings.ToLower(strings.TrimSpace(body.Variant)),
		VariantWeight:      body.VariantWeight,
		VariantDescription: strings.TrimSpace(body.VariantDescription),
		Replicas:           body.Replicas,
	}
	if err := s.ensureBaselineLanes(sess.App, sess.Branch, sess.Env, "", req.Engine); err != nil {
		httpError(w, 500, "failed to seed baseline lanes: "+err.Error())
		return
	}

	s.mu.Lock()
	s.deploys[deployID] = deploy
	s.mu.Unlock()

	if err := s.saveDeployToDB(deploy, req); err != nil {
		fmt.Fprintf(os.Stderr, "saveDeployToDB %s: %v\n", deployID, err)
	}
	s.emitDeployNotificationsByID(deployID)
	s.auditLog(deployedBy, "deploy.trigger", sess.App, fmt.Sprintf("build #%d env=%s branch=%s", buildNum, sess.Env, sess.Branch))
	s.queue <- DeployJob{ID: deployID, Req: req}
	s.broadcastSnapshot()

	s.syncMu.Lock()
	delete(s.syncSessions, sessionID)
	s.syncMu.Unlock()
	if err := s.deleteSessionFromDB(sessionID); err != nil {
		fmt.Fprintf(os.Stderr, "deleteSessionFromDB %s: %v\n", sessionID, err)
	}

	writeJSON(w, 200, map[string]any{
		"id":                deploy.ID,
		"app":               deploy.App,
		"branch":            deploy.Branch,
		"env":               deploy.Env,
		"status":            deploy.Status,
		"created_at":        deploy.CreatedAt,
		"build_number":      deploy.BuildNumber,
		"workspace_version": newWorkspaceVersion,
	})
}

// webhookAllowed returns true if the repo has not exceeded the rate limit
// (5 triggers per 60 seconds). Call sites hold no locks.
func (s *Server) webhookAllowed(repoURL string) bool {
	now := time.Now()
	cutoff := now.Add(-60 * time.Second)
	s.webhookRateMu.Lock()
	defer s.webhookRateMu.Unlock()
	// Drop repos whose hits have all aged out, so the map never accumulates
	// one permanent entry per repo URL ever seen.
	if len(s.webhookHits) > 64 {
		for k, v := range s.webhookHits {
			if k == repoURL {
				continue
			}
			if len(v) == 0 || !v[len(v)-1].After(cutoff) {
				delete(s.webhookHits, k)
			}
		}
	}
	hits := s.webhookHits[repoURL]
	var recent []time.Time
	for _, t := range hits {
		if t.After(cutoff) {
			recent = append(recent, t)
		}
	}
	if len(recent) >= 5 {
		s.webhookHits[repoURL] = recent
		return false
	}
	s.webhookHits[repoURL] = append(recent, now)
	return true
}

func (s *Server) handleGithubWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, 405, "method not allowed")
		return
	}

	// Read body once for signature verification and JSON decode. Bound the
	// read so a hostile or misbehaving sender can't balloon the daemon's heap;
	// GitHub itself caps hook payloads at 25 MB and real ones are far smaller.
	r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		httpError(w, 400, "failed to read body")
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	event := r.Header.Get("X-GitHub-Event")
	if event == "" {
		httpError(w, 400, "missing X-GitHub-Event")
		return
	}
	if s.handleGitHubAppLifecycleWebhook(w, r, event, body) {
		return
	}
	// Connected projects own their generated per-repository secret. Legacy
	// lane webhooks continue through the global/per-lane fallback below.
	if s.handleConnectedGitHubWebhook(w, r, event, body) {
		return
	}

	// Global webhook secret (fallback if no per-app secret matches).
	globalSecret := strings.TrimSpace(os.Getenv("RELAY_GITHUB_WEBHOOK_SECRET"))
	if globalSecret != "" {
		sig := r.Header.Get("X-Hub-Signature-256")
		if !verifyGithubSig256([]byte(globalSecret), body, sig) {
			httpError(w, 401, "invalid signature")
			return
		}
	}

	if event != "push" {
		writeJSON(w, 200, map[string]string{"status": "ignored", "reason": "not a push event"})
		return
	}

	var payload struct {
		Ref        string `json:"ref"`
		After      string `json:"after"`
		Repository struct {
			CloneURL string `json:"clone_url"`
			HTMLURL  string `json:"html_url"`
		} `json:"repository"`
		HeadCommit struct {
			Message string `json:"message"`
		} `json:"head_commit"`
	}

	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		httpError(w, 400, "invalid json")
		return
	}

	branch := strings.TrimPrefix(payload.Ref, "refs/heads/")
	// Try to match HTTPS clone URL or HTML URL
	repoURLs := []string{payload.Repository.CloneURL, payload.Repository.HTMLURL}
	// Also try appending/removing .git
	for _, u := range repoURLs {
		if strings.HasSuffix(u, ".git") {
			repoURLs = append(repoURLs, strings.TrimSuffix(u, ".git"))
		} else {
			repoURLs = append(repoURLs, u+".git")
		}
	}

	query := `SELECT app, env, branch, mode, host_port, COALESCE(host_port_explicit,0), service_port, public_host, COALESCE(webhook_secret,'') FROM app_state WHERE repo_url IN (` +
		strings.Repeat("?,", len(repoURLs)-1) + `?) AND branch=? AND (stopped IS NULL OR stopped=0)`
	args := make([]any, 0, len(repoURLs)+1)
	for _, u := range repoURLs {
		args = append(args, u)
	}
	args = append(args, branch)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		httpError(w, 500, "db error: "+err.Error())
		return
	}
	defer rows.Close()

	sig := r.Header.Get("X-Hub-Signature-256")

	count := 0
	matched := 0
	secretProtected := 0
	for rows.Next() {
		var st AppState
		var envS, webhookSecret string
		if err := rows.Scan(&st.App, &envS, &st.Branch, &st.Mode, &st.HostPort, &st.HostPortExplicit, &st.ServicePort, &st.PublicHost, &webhookSecret); err != nil {
			continue
		}
		st.Env = DeployEnv(envS)
		matched++

		// Per-app secret check: if the app has a webhook secret configured,
		// verify the request signature against it (overrides global check).
		if globalSecret == "" {
			if webhookSecret == "" {
				continue
			}
			secretProtected++
			if !verifyGithubSig256([]byte(webhookSecret), body, sig) {
				continue
			}
		}

		if !s.webhookAllowed(payload.Repository.CloneURL) {
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"status": "rate_limited", "triggered": 0})
			return
		}

		deployID := newID()
		commitMsg := strings.SplitN(strings.TrimSpace(payload.HeadCommit.Message), "\n", 2)[0]
		buildNum := s.nextBuildNumber(st.App)
		deploy := &Deploy{
			ID:            deployID,
			App:           st.App,
			RepoURL:       payload.Repository.CloneURL,
			Branch:        st.Branch,
			CommitSHA:     payload.After,
			Env:           st.Env,
			Status:        StatusQueued,
			CreatedAt:     time.Now(),
			LogPath:       filepath.Join(s.logsDir, deployID+".log"),
			BuildNumber:   buildNum,
			CommitMessage: commitMsg,
		}

		req := DeployRequest{
			App:              st.App,
			RepoURL:          payload.Repository.CloneURL,
			Branch:           st.Branch,
			CommitSHA:        payload.After,
			Env:              st.Env,
			Source:           "git",
			Mode:             st.Mode,
			HostPort:         st.HostPort,
			HostPortExplicit: st.HostPortExplicit,
			ServicePort:      st.ServicePort,
			PublicHost:       st.PublicHost,
			CommitMessage:    commitMsg,
		}

		s.mu.Lock()
		s.deploys[deployID] = deploy
		s.mu.Unlock()

		if err := s.saveDeployToDB(deploy, req); err != nil {
			fmt.Fprintf(os.Stderr, "saveDeployToDB %s: %v\n", deployID, err)
		}
		s.emitDeployNotificationsByID(deployID)
		shortSHA := payload.After
		if len(shortSHA) > 7 {
			shortSHA = shortSHA[:7]
		}
		s.auditLog("github", "deploy.trigger", st.App, fmt.Sprintf("build #%d commit=%s env=%s", buildNum, shortSHA, st.Env))
		s.queue <- DeployJob{ID: deployID, Req: req}
		s.broadcastSnapshot()
		count++
	}

	if globalSecret == "" && matched > 0 && secretProtected == 0 {
		httpError(w, 401, "github webhook secret required")
		return
	}
	if globalSecret == "" && secretProtected > 0 && count == 0 {
		httpError(w, 401, "invalid signature")
		return
	}

	writeJSON(w, 200, map[string]any{"status": "ok", "triggered": count})
}

func verifyGithubSig256(secret, body []byte, sigHeader string) bool {
	// header format: "sha256=<hex>"
	const prefix = "sha256="
	if !strings.HasPrefix(sigHeader, prefix) {
		return false
	}
	gotHex := strings.TrimSpace(sigHeader[len(prefix):])
	got, err := hex.DecodeString(gotHex)
	if err != nil {
		return false
	}

	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	exp := mac.Sum(nil)

	return subtle.ConstantTimeCompare(got, exp) == 1
}

// ---------------------- Rollback ----------------------

type RollbackRequest struct {
	App          string    `json:"app"`
	Branch       string    `json:"branch"`
	Env          DeployEnv `json:"env"`
	SourceEnv    DeployEnv `json:"source_env,omitempty"`
	SourceBranch string    `json:"source_branch,omitempty"`
}

func (s *Server) handleRollback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, 405, "method not allowed")
		return
	}
	var req RollbackRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, 400, "invalid json")
		return
	}
	req.Env = normalizeDeployEnv(string(req.Env))
	req.SourceEnv = normalizeDeployEnv(string(req.SourceEnv))
	if req.SourceEnv != "" && strings.TrimSpace(req.SourceBranch) == "" {
		req.SourceBranch = req.Branch
	}
	if !validDeployTarget(req.App, req.Env, req.Branch) {
		httpError(w, 400, "app, branch, env required")
		return
	}
	if req.SourceEnv == "" && strings.TrimSpace(req.SourceBranch) != "" {
		httpError(w, 400, "source_env is required when source_branch is set")
		return
	}
	if req.SourceEnv != "" && !validDeployTarget(req.App, req.SourceEnv, req.SourceBranch) {
		httpError(w, 400, "source_env and source_branch must target an existing lane")
		return
	}
	if _, ok := s.requireLaneAccess(w, r, req.App, req.Env, "deployer"); !ok {
		return
	}
	if req.SourceEnv != "" {
		if _, ok := s.requireLaneAccess(w, r, req.App, req.SourceEnv, "deployer"); !ok {
			return
		}
	}
	deployID, err := s.enqueueRollbackForLane(req, requestActorLabel(s, r), "rollback")
	if err != nil {
		httpError(w, 400, err.Error())
		return
	}
	deploy, err := s.getDeployFromDB(deployID)
	if err != nil {
		httpError(w, 500, "rollback queued but deploy could not be loaded")
		return
	}
	writeJSON(w, 200, deploy)
}

// handleRolloutAbort lets a user manually flip an in-progress canary/blue-green
// rollout back to the previously-active slot immediately, instead of waiting
// out rollout_assess_seconds for the automated health check in
// startRolloutWatch. It's the fast path (an existing container swap, not a
// full redeploy) — handleRollback (POST /api/deploys/rollback) is the
// separate, heavier "redeploy a past image" flow and doesn't touch an
// in-flight traffic split the way this does.
func (s *Server) handleRolloutAbort(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, 405, "method not allowed")
		return
	}
	var req AppActionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, 400, "invalid json")
		return
	}
	req.Env = normalizeDeployEnv(string(req.Env))
	if !validDeployTarget(req.App, req.Env, req.Branch) {
		httpError(w, 400, "app, branch, env required")
		return
	}
	if _, ok := s.requireLaneAccess(w, r, req.App, req.Env, "deployer"); !ok {
		return
	}
	st, err := s.getAppState(req.App, req.Env, req.Branch)
	if err != nil || st == nil {
		httpError(w, 404, "app not found")
		return
	}
	if normalizeActiveSlot(st.StandbySlot) == "" || strings.TrimSpace(st.RolloutStatus) != "monitoring" {
		httpError(w, 400, "no active rollout to abort")
		return
	}
	if err := s.rollbackCanary(req.App, req.Env, req.Branch, "manually aborted by "+requestActorLabel(s, r)); err != nil {
		httpError(w, 500, "rollback failed: "+err.Error())
		return
	}
	st, err = s.getAppState(req.App, req.Env, req.Branch)
	if err != nil || st == nil {
		writeJSON(w, 200, map[string]string{"status": "rolled_back"})
		return
	}
	writeJSON(w, 200, st)
}

func (s *Server) handleDeployCancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, 405, "method not allowed")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/deploys/cancel/")
	if id == "" {
		httpError(w, 400, "missing deploy id")
		return
	}
	if deploy, err := s.getDeployFromDB(id); err == nil && deploy != nil {
		if _, ok := s.requireLaneAccess(w, r, deploy.App, deploy.Env, "deployer"); !ok {
			return
		}
	}
	s.buildCancelsMu.Lock()
	cancel, ok := s.buildCancels[id]
	s.buildCancelsMu.Unlock()
	if !ok {
		httpError(w, 404, "no active build for this deploy")
		return
	}
	cancel()
	writeJSON(w, 200, map[string]string{"status": "cancelled"})
}

// ---------------------- App control (start/stop/restart) ----------------------

type AppActionRequest struct {
	App    string    `json:"app"`
	Branch string    `json:"branch"`
	Env    DeployEnv `json:"env"`
}

type LaneDeleteRequest struct {
	App     string    `json:"app"`
	Branch  string    `json:"branch"`
	Env     DeployEnv `json:"env"`
	Confirm string    `json:"confirm"`
}

type ProjectDeleteRequest struct {
	App string `json:"app"`
}

// claimLane reserves a lane against deploys and other lifecycle requests. The
// two slot names are reused by every rollout, so overlapping operations would
// replace each other's candidate. Queued deploys wait for the release.
func (s *Server) claimLane(app string, env DeployEnv, branch string) (release func(), ok bool) {
	key := fmt.Sprintf("%s__%s__%s", app, env, branch)
	if _, busy := s.building.LoadOrStore(key, true); busy {
		return nil, false
	}
	return func() {
		s.releaseHostPorts(appBaseContainerName(app, env, branch))
		s.building.Delete(key)
	}, true
}

// refreshStartedLaneRoute restores the public route of a lane that was just
// started. Routes are regenerated without stopped lanes.
func (s *Server) refreshStartedLaneRoute(st *AppState) {
	if strings.TrimSpace(st.PublicHost) == "" {
		return
	}
	if err := s.ensureGlobalProxy(); err != nil {
		fmt.Fprintf(os.Stderr, "global proxy: %v\n", err)
	}
}

func (s *Server) handleAppStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, 405, "method not allowed")
		return
	}
	var req AppActionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, 400, "invalid json")
		return
	}
	req.Env = normalizeDeployEnv(string(req.Env))
	if !validDeployTarget(req.App, req.Env, req.Branch) {
		httpError(w, 400, "app, branch, env required")
		return
	}
	if _, ok := s.requireLaneAccess(w, r, req.App, req.Env, "deployer"); !ok {
		return
	}

	release, ok := s.claimLane(req.App, req.Env, req.Branch)
	if !ok {
		httpError(w, 409, "a deploy or another start, stop or restart is running on this lane; try again when it finishes")
		return
	}
	defer release()

	lock := s.edgeProxyLock(req.App, req.Env, req.Branch)
	lock.Lock()
	defer lock.Unlock()
	if st, err := s.getAppState(req.App, req.Env, req.Branch); err == nil && st != nil {
		// Containers of the other engine can remain from an engine switch, so
		// both are stopped. Only the lane's own engine can fail the request.
		station := firstNonEmptyEngine(st.Engine) == EngineStation
		if err := s.stopStationLane(req.App, req.Env, req.Branch); err != nil && station {
			httpError(w, 500, err.Error())
			return
		}
		if station {
			if err := s.stopStationServices(req.App, req.Env, req.Branch); err != nil {
				httpError(w, 500, err.Error())
				return
			}
		}
		s.stopDockerAppLane(req.App, req.Env, req.Branch)
		if !station {
			s.stopLaneServices(req.App, req.Env, req.Branch)
		}
		st.Stopped = true
		// Ends a drain in progress; its timer would start the proxy again.
		st.StandbySlot, st.DrainUntil = "", 0
		s.constrainAppState(st)
		if err := s.saveAppState(st); err != nil {
			httpError(w, 500, "lane stopped, but saving its state failed: "+err.Error())
			return
		}
	}
	msg := "stopped"
	writeJSON(w, 200, map[string]string{"status": "stopped", "output": msg})
}

func (s *Server) handleAppStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, 405, "method not allowed")
		return
	}
	var req AppActionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, 400, "invalid json")
		return
	}
	req.Env = normalizeDeployEnv(string(req.Env))
	if !validDeployTarget(req.App, req.Env, req.Branch) {
		httpError(w, 400, "app, branch, env required")
		return
	}
	if _, ok := s.requireLaneAccess(w, r, req.App, req.Env, "deployer"); !ok {
		return
	}

	release, ok := s.claimLane(req.App, req.Env, req.Branch)
	if !ok {
		httpError(w, 409, "a deploy or another start, stop or restart is running on this lane; try again when it finishes")
		return
	}
	defer release()

	st, err := s.getAppState(req.App, req.Env, req.Branch)
	if err != nil || st == nil || st.CurrentImage == "" {
		httpError(w, 400, "no image found for app")
		return
	}
	s.constrainAppState(st)
	engine := firstNonEmptyEngine(st.Engine)
	if err := checkImageEngine(engine, st.CurrentImage); err != nil {
		httpError(w, 409, err.Error())
		return
	}
	if engine == EngineStation {
		if err := ensureStationReady(r.Context(), nil); err != nil {
			httpError(w, 503, err.Error())
			return
		}
	}

	networkName := ""
	extraEnv := map[string]string{}
	logf := func(string, ...any) {}
	controlReq := DeployRequest{
		App:              st.App,
		Branch:           st.Branch,
		Env:              st.Env,
		HostPort:         st.HostPort,
		HostPortExplicit: st.HostPortExplicit,
		ServicePort:      st.ServicePort,
		PublicHost:       st.PublicHost,
		Mode:             st.Mode,
		TrafficMode:      st.TrafficMode,
	}
	s.assignPreviewHostPort(s.runtimeForEngine(engine), &controlReq, st, nil)
	st.HostPort = firstNonZero(controlReq.HostPort, st.HostPort)
	if engine == EngineDocker {
		if err := s.clearStationLane(req.App, req.Env, req.Branch); err != nil {
			httpError(w, 500, err.Error())
			return
		}
		desiredServices, err := s.resolveCompanionSpecs(req.App, req.Env, req.Branch, s.workspaceRepoDir(req.App, req.Env, req.Branch))
		if err == nil && len(desiredServices) > 0 {
			companions, companionErr := s.orchestrateCompanions(
				logf,
				req.App,
				req.Env,
				req.Branch,
				desiredServices,
				false,
				true,
				companionFailureFatal,
			)
			if companionErr != nil {
				httpError(w, 500, companionErr.Error())
				return
			}
			networkName = companions.NetworkName
			for key, value := range companions.Environment {
				extraEnv[key] = value
			}
		}
		if _, err := s.mergeLaneSecretsIntoEnv(req.App, req.Env, req.Branch, extraEnv, nil); err != nil {
			httpError(w, http.StatusConflict, err.Error())
			return
		}
		if err := s.runContainer(nil, st.App, st.Env, st.Branch, st.CurrentImage, st.ServicePort, st.HostPort, st.HostPortExplicit, st.Mode, st.TrafficMode, st.PublicHost, networkName, extraEnv); err != nil {
			httpError(w, 500, err.Error())
			return
		}
	} else {
		if _, err := s.mergeLaneSecretsIntoEnv(req.App, req.Env, req.Branch, extraEnv, nil); err != nil {
			httpError(w, http.StatusConflict, err.Error())
			return
		}
		if err := s.runStationApp(logf, DeployRequest{
			App:              st.App,
			Env:              st.Env,
			Branch:           st.Branch,
			ServicePort:      st.ServicePort,
			HostPort:         st.HostPort,
			HostPortExplicit: st.HostPortExplicit,
			Mode:             st.Mode,
			TrafficMode:      st.TrafficMode,
			PublicHost:       st.PublicHost,
		}, st.CurrentImage, extraEnv); err != nil {
			httpError(w, 500, err.Error())
			return
		}
	}
	// The run above already stored the lane's new slot assignment. Continue
	// from that row: saving the copy read before the run would record the
	// previous slot as active again and drop anything saved in between.
	if current, err := s.getAppState(req.App, req.Env, req.Branch); err == nil && current != nil {
		if engine != EngineDocker {
			current.HostPort = st.HostPort
		}
		st = current
	}
	st.Stopped = false
	s.constrainAppState(st)
	s.refreshLaneExpiry(st, time.Now())
	_ = s.saveAppState(st)
	_ = s.setLatestDeployPreviewURL(st.App, st.Env, st.Branch, previewURLFromConfig(st.Mode, st.PublicHost, st.HostPort))
	s.refreshStartedLaneRoute(st)

	writeJSON(w, 200, map[string]string{"status": "started"})
}

func (s *Server) handleAppRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, 405, "method not allowed")
		return
	}
	var req AppActionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, 400, "invalid json")
		return
	}
	req.Env = normalizeDeployEnv(string(req.Env))
	if !validDeployTarget(req.App, req.Env, req.Branch) {
		httpError(w, 400, "app, branch, env required")
		return
	}
	if _, ok := s.requireLaneAccess(w, r, req.App, req.Env, "deployer"); !ok {
		return
	}

	release, ok := s.claimLane(req.App, req.Env, req.Branch)
	if !ok {
		httpError(w, 409, "a deploy or another start, stop or restart is running on this lane; try again when it finishes")
		return
	}
	defer release()

	st, err := s.getAppState(req.App, req.Env, req.Branch)
	if err != nil || st == nil || st.CurrentImage == "" {
		httpError(w, 400, "no image found for app")
		return
	}
	s.constrainAppState(st)
	engine := firstNonEmptyEngine(st.Engine)
	if err := checkImageEngine(engine, st.CurrentImage); err != nil {
		httpError(w, 409, err.Error())
		return
	}
	if engine == EngineStation {
		if err := ensureStationReady(r.Context(), nil); err != nil {
			httpError(w, 503, err.Error())
			return
		}
	}
	controlReq := DeployRequest{
		App:              st.App,
		Branch:           st.Branch,
		Env:              st.Env,
		HostPort:         st.HostPort,
		HostPortExplicit: st.HostPortExplicit,
		ServicePort:      st.ServicePort,
		PublicHost:       st.PublicHost,
		Mode:             st.Mode,
		TrafficMode:      st.TrafficMode,
	}
	s.assignPreviewHostPort(s.runtimeForEngine(engine), &controlReq, st, nil)
	st.HostPort = firstNonZero(controlReq.HostPort, st.HostPort)

	networkName := ""
	extraEnv := map[string]string{}
	logf := func(string, ...any) {}
	if engine == EngineDocker {
		if err := s.clearStationLane(req.App, req.Env, req.Branch); err != nil {
			httpError(w, 500, err.Error())
			return
		}
		desiredServices, err := s.resolveCompanionSpecs(req.App, req.Env, req.Branch, s.workspaceRepoDir(req.App, req.Env, req.Branch))
		if err == nil && len(desiredServices) > 0 {
			companions, companionErr := s.orchestrateCompanions(
				logf,
				req.App,
				req.Env,
				req.Branch,
				desiredServices,
				false,
				true,
				companionFailureFatal,
			)
			if companionErr != nil {
				httpError(w, 500, companionErr.Error())
				return
			}
			networkName = companions.NetworkName
			for key, value := range companions.Environment {
				extraEnv[key] = value
			}
		}
		if _, err := s.mergeLaneSecretsIntoEnv(req.App, req.Env, req.Branch, extraEnv, nil); err != nil {
			httpError(w, http.StatusConflict, err.Error())
			return
		}
		if err := s.runContainer(nil, st.App, st.Env, st.Branch, st.CurrentImage, st.ServicePort, st.HostPort, st.HostPortExplicit, st.Mode, st.TrafficMode, st.PublicHost, networkName, extraEnv); err != nil {
			httpError(w, 500, err.Error())
			return
		}
	} else {
		if _, err := s.mergeLaneSecretsIntoEnv(req.App, req.Env, req.Branch, extraEnv, nil); err != nil {
			httpError(w, http.StatusConflict, err.Error())
			return
		}
		if err := s.runStationApp(logf, DeployRequest{
			App:              st.App,
			Env:              st.Env,
			Branch:           st.Branch,
			ServicePort:      st.ServicePort,
			HostPort:         st.HostPort,
			HostPortExplicit: st.HostPortExplicit,
			Mode:             st.Mode,
			TrafficMode:      st.TrafficMode,
			PublicHost:       st.PublicHost,
		}, st.CurrentImage, extraEnv); err != nil {
			httpError(w, 500, err.Error())
			return
		}
	}
	// The run above already stored the lane's new slot assignment. Continue
	// from that row: saving the copy read before the run would record the
	// previous slot as active again and drop anything saved in between.
	if current, err := s.getAppState(req.App, req.Env, req.Branch); err == nil && current != nil {
		if engine != EngineDocker {
			current.HostPort = st.HostPort
		}
		st = current
	}
	st.Stopped = false
	s.constrainAppState(st)
	s.refreshLaneExpiry(st, time.Now())
	_ = s.saveAppState(st)
	_ = s.setLatestDeployPreviewURL(st.App, st.Env, st.Branch, previewURLFromConfig(st.Mode, st.PublicHost, st.HostPort))
	s.refreshStartedLaneRoute(st)
	writeJSON(w, 200, map[string]string{"status": "restarted"})
}

func (s *Server) handleAppConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		var body struct {
			App                  string    `json:"app"`
			Env                  DeployEnv `json:"env"`
			Branch               string    `json:"branch"`
			RepoURL              *string   `json:"repo_url"`
			ProjectRoot          *string   `json:"project_root"`
			BuildContext         *string   `json:"build_context"`
			Dockerfile           *string   `json:"dockerfile"`
			Engine               *string   `json:"engine"`
			Mode                 *string   `json:"mode"`
			TrafficMode          *string   `json:"traffic_mode"`
			AccessPolicy         *string   `json:"access_policy"`
			IPAllowlist          *string   `json:"ip_allowlist"`
			ExpiresAt            *int64    `json:"expires_at"`
			HostPort             *int      `json:"host_port"`
			ServicePort          *int      `json:"service_port"`
			PublicHost           *string   `json:"public_host"`
			PublicHosts          *[]string `json:"public_hosts"`
			WebhookSecret        *string   `json:"webhook_secret"`
			NotificationWebhooks *string   `json:"notification_webhooks"`
			TrafficSplitPercent  *int      `json:"traffic_split_percent"`
			RolloutMinRequests   *int      `json:"rollout_min_requests"`
			RolloutErrorPercent  *float64  `json:"rollout_error_percent"`
			RolloutAssessSeconds *int      `json:"rollout_assess_seconds"`
			CPULimit             *string   `json:"cpu_limit"`
			MemLimit             *string   `json:"mem_limit"`
			ResourceMode         *string   `json:"resource_mode"`
			Volumes              *[]string `json:"volumes"`
			GitToken             *string   `json:"git_token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			httpError(w, 400, "invalid json")
			return
		}
		body.Env = normalizeDeployEnv(string(body.Env))
		if !validDeployTarget(body.App, body.Env, body.Branch) {
			httpError(w, 400, "app, branch, env required")
			return
		}
		if _, ok := s.requireLaneAccess(w, r, body.App, body.Env, "deployer"); !ok {
			return
		}

		var previousState *AppState
		// Configuration and slot switches share ownership of the live route.
		// Serialize the read/save/reload sequence with deployments and drains.
		laneLock := s.edgeProxyLock(body.App, body.Env, body.Branch)
		laneLock.Lock()
		defer laneLock.Unlock()
		st, stateErr := s.getAppState(body.App, body.Env, body.Branch)
		if errors.Is(stateErr, sql.ErrNoRows) {
			// A lane that does not exist yet is created by this request.
			st, stateErr = nil, nil
		}
		if stateErr != nil {
			httpError(w, 500, "failed to load app state: "+stateErr.Error())
			return
		}
		if st != nil {
			copyState := *st
			previousState = &copyState
		}
		if st == nil {
			st = &AppState{
				App:    body.App,
				Env:    body.Env,
				Branch: body.Branch,
				Engine: detectDefaultEngine(),
			}
		}
		st.Engine = firstNonEmptyEngine(st.Engine)

		if body.RepoURL != nil {
			st.RepoURL = strings.TrimSpace(*body.RepoURL)
		}
		if body.ProjectRoot != nil {
			value, err := cleanRepoRelativePath(*body.ProjectRoot)
			if err != nil {
				httpError(w, 400, "project_root "+err.Error())
				return
			}
			st.ProjectRoot = value
		}
		if body.BuildContext != nil {
			value, err := cleanRepoRelativePath(*body.BuildContext)
			if err != nil {
				httpError(w, 400, "build_context "+err.Error())
				return
			}
			st.BuildContext = value
		}
		if body.Dockerfile != nil {
			value, err := cleanRepoRelativePath(*body.Dockerfile)
			if err != nil {
				httpError(w, 400, "dockerfile "+err.Error())
				return
			}
			st.Dockerfile = value
		}
		if body.Engine != nil {
			engine := normalizeEngine(*body.Engine)
			if engine == "" {
				httpError(w, 400, "engine must be docker or station")
				return
			}
			st.Engine = engine
		}
		if body.Mode != nil {
			mode := strings.ToLower(strings.TrimSpace(*body.Mode))
			if mode != "" && mode != "port" && mode != "traefik" && !directMode(mode) {
				httpError(w, 400, "mode must be port, traefik, tcp, udp, tcp+udp, turn or worker")
				return
			}
			st.Mode = mode
		}
		if body.TrafficMode != nil {
			trafficMode := normalizeTrafficMode(*body.TrafficMode)
			if trafficMode == "" {
				httpError(w, 400, "traffic_mode must be edge, canary, or session")
				return
			}
			st.TrafficMode = trafficMode
			// Session handoff sends all new visitors to the new slot. A
			// percentage split belongs to the separate edge canary policy.
			if trafficMode == "session" && body.TrafficSplitPercent == nil &&
				(previousState == nil || previousState.TrafficMode != "session") {
				st.TrafficSplitPercent = 100
			}
		}
		if body.AccessPolicy != nil {
			accessPolicy := normalizeAccessPolicy(*body.AccessPolicy)
			if accessPolicy == "" {
				httpError(w, 400, "access_policy must be public, relay-login, signed-link, or ip-allowlist")
				return
			}
			st.AccessPolicy = accessPolicy
		}
		if body.IPAllowlist != nil {
			st.IPAllowlist = normalizeIPAllowlist(*body.IPAllowlist)
		}
		if body.ExpiresAt != nil && *body.ExpiresAt != st.ExpiresAt {
			if err := validateLaneExpiry(st.Env, *body.ExpiresAt, time.Now()); err != nil {
				httpError(w, 400, err.Error())
				return
			}
			st.ExpiresAt = *body.ExpiresAt
		}
		if body.HostPort != nil {
			if *body.HostPort < 0 {
				httpError(w, 400, "host_port must be >= 0")
				return
			}
			st.HostPort = *body.HostPort
			st.HostPortExplicit = *body.HostPort > 0
		}
		if body.ServicePort != nil {
			if *body.ServicePort < 0 {
				httpError(w, 400, "service_port must be >= 0")
				return
			}
			st.ServicePort = *body.ServicePort
		}
		if body.PublicHost != nil {
			publicHost := strings.TrimSpace(*body.PublicHost)
			if err := validateProxyHostname(publicHost, "public_host"); err != nil {
				httpError(w, 400, err.Error())
				return
			}
			if publicHost != "" && (normalizedHostname(publicHost) == normalizedRequestHost(r) || normalizedHostname(publicHost) == normalizedHostname(s.serverDashboardHost())) {
				httpError(w, 400, "public_host cannot match the Relay dashboard host; use a different subdomain for apps")
				return
			}
			st.PublicHost = publicHost
		}
		if body.PublicHosts != nil {
			primary, hosts := canonicalizePublicHosts(st.PublicHost, *body.PublicHosts)
			if err := validateAppPublicHosts(hosts, normalizedRequestHost(r), s.serverDashboardHost()); err != nil {
				httpError(w, 400, err.Error())
				return
			}
			st.PublicHost = primary
			st.PublicHosts = hosts
		}
		st.PublicHost, st.PublicHosts = canonicalizePublicHosts(st.PublicHost, st.PublicHosts)
		if body.WebhookSecret != nil {
			st.WebhookSecret = strings.TrimSpace(*body.WebhookSecret)
		}
		if body.NotificationWebhooks != nil {
			if err := validateNotificationWebhooks(*body.NotificationWebhooks); err != nil {
				httpError(w, 400, err.Error())
				return
			}
			st.NotificationWebhooks = normalizeNotificationWebhooks(*body.NotificationWebhooks)
		}
		if body.TrafficSplitPercent != nil {
			if *body.TrafficSplitPercent < 1 || *body.TrafficSplitPercent > 100 {
				httpError(w, 400, "traffic_split_percent must be between 1 and 100")
				return
			}
			st.TrafficSplitPercent = *body.TrafficSplitPercent
		}
		if st.TrafficMode == "session" {
			st.TrafficSplitPercent = 100
		}
		if body.RolloutMinRequests != nil {
			if *body.RolloutMinRequests < 1 {
				httpError(w, 400, "rollout_min_requests must be at least 1")
				return
			}
			st.RolloutMinRequests = *body.RolloutMinRequests
		}
		if body.RolloutErrorPercent != nil {
			if *body.RolloutErrorPercent <= 0 || *body.RolloutErrorPercent > 100 {
				httpError(w, 400, "rollout_error_percent must be greater than 0 and at most 100")
				return
			}
			st.RolloutErrorPercent = *body.RolloutErrorPercent
		}
		if body.RolloutAssessSeconds != nil {
			if *body.RolloutAssessSeconds < 30 {
				httpError(w, 400, "rollout_assess_seconds must be at least 30")
				return
			}
			st.RolloutAssessSeconds = *body.RolloutAssessSeconds
		}
		if body.CPULimit != nil {
			st.CPULimit = strings.TrimSpace(*body.CPULimit)
		}
		if body.MemLimit != nil {
			st.MemLimit = strings.TrimSpace(*body.MemLimit)
		}
		if body.ResourceMode != nil {
			mode := strings.TrimSpace(*body.ResourceMode)
			if mode != "" && mode != "manual" && mode != "auto" {
				httpError(w, 400, "resource_mode must be manual or auto")
				return
			}
			st.ResourceMode = mode
		}
		if body.Volumes != nil {
			cleaned := make([]string, 0, len(*body.Volumes))
			for _, v := range *body.Volumes {
				if t := strings.TrimSpace(v); t != "" {
					cleaned = append(cleaned, t)
				}
			}
			st.Volumes = cleaned
		}
		if body.GitToken != nil {
			st.GitToken = strings.TrimSpace(*body.GitToken)
			if st.GitToken != "" {
				enc, err := s.encryptSecret(st.GitToken)
				if err != nil {
					httpError(w, http.StatusConflict, "failed to save git token: "+err.Error())
					return
				}
				st.GitToken = enc
			}
		}
		if normalizeAccessPolicy(st.AccessPolicy) == AccessPolicyIPAllowlist && strings.TrimSpace(st.IPAllowlist) == "" {
			httpError(w, 400, "ip_allowlist is required when access_policy is ip-allowlist")
			return
		}
		policy := s.lanePolicy(st.Env)
		if normalizeAccessPolicy(st.AccessPolicy) == "" {
			st.AccessPolicy = policy.DefaultAccessPolicy
		}
		if previousState != nil && !previousState.Stopped && previousState.CurrentImage != "" && (directMode(previousState.Mode) || directMode(st.Mode)) && (st.Mode != previousState.Mode || st.HostPort != previousState.HostPort || st.ServicePort != previousState.ServicePort || st.Engine != previousState.Engine) {
			httpError(w, 409, "stop the lane before changing direct bindings in settings")
			return
		}
		// Switching a live lane would leave the old engine's containers serving
		// with nothing tracking them. Returning to the engine that built the
		// current image stays possible, so a lane is never stuck.
		if previousState != nil && !previousState.Stopped && st.Engine != firstNonEmptyEngine(previousState.Engine) &&
			checkImageEngine(st.Engine, previousState.CurrentImage) != nil {
			httpError(w, 409, fmt.Sprintf("stop the lane before switching engines, then deploy to build it for %s and start it", st.Engine))
			return
		}
		if directMode(st.Mode) {
			if err := validateDirect(DeployRequest{Mode: st.Mode, HostPort: st.HostPort, ServicePort: st.ServicePort, TrafficMode: st.TrafficMode}, firstNonEmptyEngine(st.Engine), st); err != nil {
				httpError(w, 400, err.Error())
				return
			}
		}
		if previousState != nil && previousState.TrafficMode != st.TrafficMode &&
			normalizeActiveSlot(previousState.StandbySlot) != "" {
			httpError(w, 409, "wait for the previous version to drain before changing traffic mode")
			return
		}
		s.constrainAppState(st)
		if err := s.saveAppState(st); err != nil {
			httpError(w, 500, "failed to save app state: "+err.Error())
			return
		}
		proxyNeedsRefresh := false
		if previousState == nil {
			proxyNeedsRefresh = len(st.PublicHosts) > 0
		} else {
			proxyNeedsRefresh = !samePublicHosts(previousState.PublicHosts, st.PublicHosts) || previousState.HostPort != st.HostPort
		}
		if proxyNeedsRefresh {
			if err := s.ensureGlobalProxy(); err != nil && globalProxyConfigApplied(err) {
				// The new routes are live; only some other lane could not be
				// attached. Rolling this lane back would leave the saved hosts
				// behind what the proxy serves until the next deploy drops them.
				fmt.Fprintf(os.Stderr, "global proxy: %v\n", err)
			} else if err != nil {
				if previousState != nil {
					_ = s.saveAppState(previousState)
				} else {
					_, _ = s.db.Exec(`DELETE FROM app_state WHERE app=? AND env=? AND branch=?`, st.App, string(st.Env), st.Branch)
					s.edgeRoutesChanged()
				}
				// Put the proxy back in step with the restored lane settings.
				_ = s.ensureGlobalProxy()
				httpError(w, 500, "failed to refresh global proxy: "+err.Error())
				return
			}
		}
		// Apply a traffic-policy change to a live lane immediately. In
		// particular, this gives active visitors a slot cookie before the next
		// deployment makes that slot the standby target.
		if previousState != nil && (previousState.TrafficMode != st.TrafficMode ||
			previousState.AccessPolicy != st.AccessPolicy || previousState.IPAllowlist != st.IPAllowlist ||
			previousState.TrafficSplitPercent != st.TrafficSplitPercent || previousState.ServicePort != st.ServicePort ||
			previousState.Mode != st.Mode || previousState.HostPort != st.HostPort || previousState.PublicHost != st.PublicHost) {
			if err := s.refreshLiveLaneTrafficPolicyLocked(st, previousState); err != nil {
				_ = s.saveAppState(previousState)
				if proxyNeedsRefresh {
					// The global proxy already took the new hosts above.
					_ = s.ensureGlobalProxy()
				}
				httpError(w, 500, "failed to apply traffic policy: "+err.Error())
				return
			}
		}
		s.broadcastSnapshot()
		writeJSON(w, 200, st)

	case http.MethodGet:
		app := r.URL.Query().Get("app")
		env := r.URL.Query().Get("env")
		branch := r.URL.Query().Get("branch")
		if app == "" {
			httpError(w, 400, "app required")
			return
		}
		e := normalizeDeployEnv(env)
		if !isKnownDeployEnv(e) {
			writeJSON(w, 200, map[string]any{})
			return
		}
		if _, ok := s.requireLaneAccess(w, r, app, e, "viewer"); !ok {
			return
		}
		st, err := s.getAppState(app, e, branch)
		if err != nil {
			// Not found or other DB error: return empty object so UI can continue.
			writeJSON(w, 200, map[string]any{})
			return
		}
		if st == nil {
			writeJSON(w, 200, map[string]any{})
			return
		}
		// Marshal AppState then inject git_token_set so the token itself is never in responses.
		stBytes, _ := json.Marshal(st)
		var stMap map[string]any
		_ = json.Unmarshal(stBytes, &stMap)
		stMap["git_token_set"] = st.GitToken != ""
		if sess := s.validateUserSession(r); !s.hasUsers() || r.Context().Value(ctxKeySocket) == true || sess != nil && s.laneAccessAllowed(sess, app, e, "deployer") {
			stMap["notification_signing_secret"] = s.notificationSigningSecret(app, e, branch)
		}
		writeJSON(w, 200, stMap)

	default:
		httpError(w, 405, "method not allowed")
	}
}

func (s *Server) handleAppCompanions(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		app := r.URL.Query().Get("app")
		env := DeployEnv(r.URL.Query().Get("env"))
		branch := r.URL.Query().Get("branch")
		env = normalizeDeployEnv(string(env))
		if !validDeployTarget(app, env, branch) {
			httpError(w, 400, "app, branch, env required")
			return
		}
		if _, ok := s.requireLaneAccess(w, r, app, env, "viewer"); !ok {
			return
		}
		specs, err := s.getServiceSpecs(app, string(env), branch)
		if err != nil {
			httpError(w, 500, err.Error())
			return
		}
		repoSpecs, _ := s.resolveCompanionSpecs(app, env, branch, s.workspaceRepoDir(app, env, branch))
		running, _ := s.getProjectServices(app, string(env), branch)
		runningByName := map[string]ProjectService{}
		for _, svc := range running {
			runningByName[svc.Name] = svc
		}
		type companionItem struct {
			Config    ServiceConfig   `json:"config"`
			Running   *ProjectService `json:"running,omitempty"`
			Managed   bool            `json:"managed"`
			Source    string          `json:"source,omitempty"`
			UpdatedAt int64           `json:"updated_at,omitempty"`
		}
		merged := map[string]companionItem{}
		for _, svc := range repoSpecs {
			item := companionItem{Config: svc, Managed: false, Source: "repo"}
			if running, ok := runningByName[svc.Name]; ok {
				run := running
				item.Running = &run
			}
			merged[svc.Name] = item
		}
		for _, rec := range specs {
			item := companionItem{
				Config:    rec.Config,
				Managed:   true,
				Source:    "agent",
				UpdatedAt: rec.UpdatedAt,
			}
			if existing, ok := merged[rec.Config.Name]; ok && existing.Source == "repo" {
				item.Source = "merged"
			}
			if running, ok := runningByName[rec.Config.Name]; ok {
				run := running
				item.Running = &run
			}
			merged[rec.Config.Name] = item
		}
		names := make([]string, 0, len(merged))
		for name := range merged {
			names = append(names, name)
		}
		sort.Strings(names)
		items := make([]companionItem, 0, len(names))
		for _, name := range names {
			items = append(items, merged[name])
		}
		writeJSON(w, 200, items)
	case http.MethodPost:
		var body struct {
			App    string        `json:"app"`
			Env    DeployEnv     `json:"env"`
			Branch string        `json:"branch"`
			Config ServiceConfig `json:"config"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			httpError(w, 400, "invalid json")
			return
		}
		body.Env = normalizeDeployEnv(string(body.Env))
		if !validDeployTarget(body.App, body.Env, body.Branch) {
			httpError(w, 400, "app, branch, env required")
			return
		}
		if _, ok := s.requireLaneAccess(w, r, body.App, body.Env, "deployer"); !ok {
			return
		}
		cfg := normalizeServiceConfig(body.Config)
		if cfg.Name == "" {
			httpError(w, 400, "companion name required")
			return
		}
		if cfg.Type == "" {
			cfg.Type = "custom"
		}
		cfg.Type = defaultServiceType(cfg.Type)
		if (cfg.Type == "custom" || cfg.Type == "worker") && serviceImageName(cfg) == "" {
			httpError(w, 400, "custom and worker companions need an image")
			return
		}
		if err := s.saveServiceSpec(body.App, string(body.Env), body.Branch, cfg); err != nil {
			httpError(w, 500, err.Error())
			return
		}
		if cfg.Stopped || cfg.Disabled {
			s.stopProjectServiceRuntime(body.App, string(body.Env), body.Branch, cfg.Name)
		} else if s.appLaneRunning(body.App, body.Env, body.Branch) && serviceShouldRun(cfg) {
			logf := func(string, ...any) {}
			if _, err := s.controlCompanion(logf, body.App, body.Env, body.Branch, cfg, false); err != nil {
				httpError(w, 500, err.Error())
				return
			}
		}
		s.broadcastSnapshot()
		writeJSON(w, 200, cfg)
	case http.MethodDelete:
		app := r.URL.Query().Get("app")
		env := string(normalizeDeployEnv(r.URL.Query().Get("env")))
		branch := r.URL.Query().Get("branch")
		name := r.URL.Query().Get("name")
		if app == "" || branch == "" || name == "" || !isKnownDeployEnv(DeployEnv(env)) {
			httpError(w, 400, "app, branch, env, name required")
			return
		}
		if _, ok := s.requireLaneAccess(w, r, app, DeployEnv(env), "deployer"); !ok {
			return
		}
		keepDisabled := false
		if cfg, err := readProjectConfig(s.workspaceRepoDir(app, DeployEnv(env), branch)); err == nil && cfg != nil {
			for _, repoSvc := range cfg.Services {
				if normalizeServiceConfig(repoSvc).Name == name {
					keepDisabled = true
					break
				}
			}
		}
		if keepDisabled {
			_ = s.saveServiceSpec(app, env, branch, ServiceConfig{Name: name, Type: "custom", Disabled: true})
		} else {
			_ = s.deleteServiceSpec(app, env, branch, name)
		}
		removed, _ := s.getProjectService(app, env, branch, name)
		s.stopProjectServiceRuntime(app, env, branch, name)
		if removed != nil {
			s.forgetMissingStationVolume(*removed)
		}
		s.broadcastSnapshot()
		writeJSON(w, 200, map[string]string{"status": "deleted"})
	default:
		httpError(w, 405, "method not allowed")
	}
}

func (s *Server) handleCompanionRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, 405, "method not allowed")
		return
	}
	var body struct {
		App    string    `json:"app"`
		Env    DeployEnv `json:"env"`
		Branch string    `json:"branch"`
		Name   string    `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, 400, "invalid json")
		return
	}
	body.Env = normalizeDeployEnv(string(body.Env))
	if body.App == "" || body.Branch == "" || body.Name == "" || !isKnownDeployEnv(body.Env) {
		httpError(w, 400, "app, branch, env, name required")
		return
	}
	if _, ok := s.requireLaneAccess(w, r, body.App, body.Env, "deployer"); !ok {
		return
	}
	var selected *ServiceConfig
	specs, err := s.resolveCompanionSpecs(body.App, body.Env, body.Branch, s.workspaceRepoDir(body.App, body.Env, body.Branch))
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	for _, rec := range specs {
		if rec.Name == body.Name {
			cfg := rec
			selected = &cfg
			break
		}
	}
	if selected == nil {
		httpError(w, 404, "companion not found")
		return
	}
	if selected.Stopped {
		httpError(w, 409, "companion is kept off")
		return
	}
	logf := func(string, ...any) {}
	if _, err := s.controlCompanion(logf, body.App, body.Env, body.Branch, *selected, true); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	s.broadcastSnapshot()
	writeJSON(w, 200, map[string]string{"status": "restarted"})
}

func validSecretEnvKey(key string) bool {
	key = strings.TrimSpace(key)
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		ch := key[i]
		isAlpha := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
		isDigit := ch >= '0' && ch <= '9'
		if i == 0 {
			if !isAlpha && ch != '_' {
				return false
			}
			continue
		}
		if !isAlpha && !isDigit && ch != '_' {
			return false
		}
	}
	return true
}

func parseRawSecretEnvText(raw string) (map[string]string, error) {
	out := map[string]string{}
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	for idx := 0; idx < len(lines); idx++ {
		line := strings.TrimSpace(lines[idx])
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		eq := strings.Index(line, "=")
		if eq <= 0 {
			return nil, fmt.Errorf("line %d must be KEY=VALUE", idx+1)
		}
		key := strings.TrimSpace(line[:eq])
		if !validSecretEnvKey(key) {
			return nil, fmt.Errorf("line %d has invalid key %q", idx+1, key)
		}
		value := strings.TrimSpace(line[eq+1:])
		if joined, n := joinQuotedEnvLines(strings.TrimLeft(lines[idx][strings.Index(lines[idx], "=")+1:], " \t"), lines[idx+1:]); n > 0 {
			value = joined
			idx += n
		}
		if len(value) >= 2 {
			if (strings.HasPrefix(value, "`") && strings.HasSuffix(value, "`")) || (strings.HasPrefix(value, "\"") && strings.HasSuffix(value, "\"")) || (strings.HasPrefix(value, "'") && strings.HasSuffix(value, "'")) {
				value = value[1 : len(value)-1]
			}
		}
		out[key] = value
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no KEY=VALUE pairs found")
	}
	return out, nil
}

func (s *Server) handleAppSecrets(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		app := r.URL.Query().Get("app")
		env := normalizeDeployEnv(r.URL.Query().Get("env"))
		branch := r.URL.Query().Get("branch")
		if !validDeployTarget(app, env, branch) {
			httpError(w, 400, "app, env, and branch required")
			return
		}
		if _, ok := s.requireLaneAccess(w, r, app, env, "viewer"); !ok {
			return
		}

		query := `SELECT app, env, branch, key, value FROM app_secrets WHERE app=?`
		args := []any{app}
		if env != "" {
			query += ` AND (env=? OR env='')`
			args = append(args, string(env))
		}
		if branch != "" {
			query += ` AND (branch=? OR branch='')`
			args = append(args, branch)
		}

		rows, err := s.db.Query(query, args...)
		if err != nil {
			httpError(w, 500, err.Error())
			return
		}
		defer rows.Close()

		out := []AppSecret{}
		for rows.Next() {
			var sec AppSecret
			if err := rows.Scan(&sec.App, &sec.Env, &sec.Branch, &sec.Key, &sec.Value); err != nil {
				continue
			}
			// Returning a placeholder would let an editor save it back over the
			// real value.
			if sec.Value, err = s.decryptSecret(sec.Value); err != nil {
				httpError(w, http.StatusConflict, fmt.Sprintf("secret %s: %v", sec.Key, err))
				return
			}
			out = append(out, sec)
		}
		writeJSON(w, 200, out)

	case http.MethodPost:
		var body struct {
			App     string `json:"app"`
			Env     string `json:"env"`
			Branch  string `json:"branch"`
			Key     string `json:"key"`
			Value   string `json:"value"`
			Raw     string `json:"raw"`
			Replace bool   `json:"replace"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			httpError(w, 400, "invalid json")
			return
		}
		body.Env = string(normalizeDeployEnv(body.Env))
		body.App = strings.TrimSpace(body.App)
		body.Branch = strings.TrimSpace(body.Branch)
		body.Key = strings.TrimSpace(body.Key)
		raw := strings.TrimSpace(body.Raw)
		if body.App == "" || !isKnownDeployEnv(DeployEnv(body.Env)) || body.Branch == "" {
			httpError(w, 400, "app, env, and branch required")
			return
		}
		if _, ok := s.requireLaneAccess(w, r, body.App, DeployEnv(body.Env), "deployer"); !ok {
			return
		}
		actor := ""
		if userSess := s.validateUserSession(r); userSess != nil {
			actor = userSess.Username
		}
		if raw != "" {
			pairs, err := parseRawSecretEnvText(raw)
			if err != nil {
				httpError(w, 400, "invalid raw env: "+err.Error())
				return
			}
			tx, err := s.db.Begin()
			if err != nil {
				httpError(w, 500, "failed to start secret transaction: "+err.Error())
				return
			}
			if body.Replace {
				if _, err := tx.Exec(`DELETE FROM app_secrets WHERE app=? AND env=? AND branch=?`, body.App, body.Env, body.Branch); err != nil {
					_ = tx.Rollback()
					httpError(w, 500, "failed to replace secrets: "+err.Error())
					return
				}
			}
			keys := make([]string, 0, len(pairs))
			for key := range pairs {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				encrypted, err := s.encryptSecret(pairs[key])
				if err != nil {
					_ = tx.Rollback()
					httpError(w, http.StatusConflict, "failed to save secret: "+err.Error())
					return
				}
				if _, err := tx.Exec(`INSERT OR REPLACE INTO app_secrets (app, env, branch, key, value) VALUES (?, ?, ?, ?, ?)`,
					body.App, body.Env, body.Branch, key, encrypted); err != nil {
					_ = tx.Rollback()
					httpError(w, 500, "failed to save secret: "+err.Error())
					return
				}
			}
			if err := tx.Commit(); err != nil {
				httpError(w, 500, "failed to commit secrets: "+err.Error())
				return
			}
			s.auditLog(actor, "secret.bulk_set", body.App, fmt.Sprintf("count=%d env=%s branch=%s replace=%v", len(keys), body.Env, body.Branch, body.Replace))
			writeJSON(w, 200, map[string]any{"ok": true, "count": len(keys), "replace": body.Replace})
			return
		}
		if body.Key == "" {
			httpError(w, 400, "key required")
			return
		}
		if !validSecretEnvKey(body.Key) {
			httpError(w, 400, "key must match [A-Za-z_][A-Za-z0-9_]*")
			return
		}
		encrypted, err := s.encryptSecret(body.Value)
		if err != nil {
			httpError(w, http.StatusConflict, "failed to save secret: "+err.Error())
			return
		}
		if _, err := s.db.Exec(`INSERT OR REPLACE INTO app_secrets (app, env, branch, key, value) VALUES (?, ?, ?, ?, ?)`,
			body.App, body.Env, body.Branch, body.Key, encrypted); err != nil {
			httpError(w, 500, "failed to save secret: "+err.Error())
			return
		}
		// Audit secret writes (log key name only, never the value)
		s.auditLog(actor, "secret.set", body.App, fmt.Sprintf("key=%s env=%s branch=%s", body.Key, body.Env, body.Branch))
		writeJSON(w, 200, map[string]bool{"ok": true})

	case http.MethodDelete:
		app := r.URL.Query().Get("app")
		env := normalizeDeployEnv(r.URL.Query().Get("env"))
		branch := r.URL.Query().Get("branch")
		key := r.URL.Query().Get("key")
		if !validDeployTarget(app, env, branch) || key == "" {
			httpError(w, 400, "app, env, branch, and key required")
			return
		}
		if _, ok := s.requireLaneAccess(w, r, app, env, "deployer"); !ok {
			return
		}

		_, err := s.db.Exec(`DELETE FROM app_secrets WHERE app=? AND env=? AND branch=? AND key=?`,
			app, string(env), branch, key)
		if err != nil {
			httpError(w, 500, "failed to delete secret: "+err.Error())
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})

	default:
		httpError(w, 405, "method not allowed")
	}
}

func (s *Server) getAppSecrets(app string, env DeployEnv, branch string) (map[string]string, error) {
	rows, err := s.db.Query(`SELECT key, value, env, branch FROM app_secrets WHERE app=?`, app)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	res := make(map[string]string)

	type entry struct {
		val         string
		specificity int
	}
	entries := make(map[string]entry)

	for rows.Next() {
		var k, v, e, b string
		if err := rows.Scan(&k, &v, &e, &b); err != nil {
			continue
		}
		spec := 0
		if e == string(env) {
			spec += 2
		} else if e != "" {
			continue
		}

		if b == branch {
			spec += 1
		} else if b != "" {
			continue
		}

		if cur, ok := entries[k]; !ok || spec >= cur.specificity {
			entries[k] = entry{val: v, specificity: spec}
		}
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	for k, e := range entries {
		if res[k], err = s.decryptSecret(e.val); err != nil {
			return nil, fmt.Errorf("secret %s: %w", k, err)
		}
	}
	return res, nil
}

func (s *Server) mergeLaneSecretsIntoEnv(app string, env DeployEnv, branch string, target map[string]string, log func(string, ...any)) (int, error) {
	if target == nil {
		return 0, nil
	}
	secs, err := s.getAppSecrets(app, env, branch)
	if err != nil {
		return 0, fmt.Errorf("load lane secrets: %w", err)
	}
	for k, v := range secs {
		if log != nil && target[k] != "" && target[k] != v && strings.HasSuffix(k, "_URL") {
			log("warning: lane secret %s overrides the generated companion URL", k)
		}
		if log != nil && k == "DATABASE_URL" && target["DB_URL"] != "" {
			log("warning: both DATABASE_URL and DB_URL are set. Check which your app uses")
		}
		target[k] = v
	}
	return len(secs), nil
}

func scrubWorkspaceEnvFiles(repoDir string) (int, error) {
	removed := 0
	walkErr := filepath.Walk(repoDir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info == nil || info.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(repoDir, p)
		if relErr != nil {
			return nil
		}
		if !isIgnoredWorkspaceEnvPath(rel) {
			return nil
		}
		if rmErr := os.Remove(p); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return rmErr
		}
		removed++
		return nil
	})
	if walkErr != nil {
		return removed, walkErr
	}
	return removed, nil
}

// ---------------------- Worker / Deploy pipeline ----------------------

func (s *Server) worker(n int) {
	if n <= 0 {
		n = 1
	}
	for i := 0; i < n; i++ {
		go func() {
			for job := range s.queue {
				s.runDeploy(job)
			}
		}()
	}
}

func (s *Server) runDeploy(job DeployJob) {
	req := job.Req
	lockKey := fmt.Sprintf("%s__%s__%s", req.App, req.Env, req.Branch)
	var d *Deploy

	defer func() {
		if r := recover(); r != nil {
			if d != nil {
				end := time.Now()
				if d.StartedAt == nil {
					started := end
					d.StartedAt = &started
				}
				d.Status = StatusFailed
				d.EndedAt = &end
				d.Error = fmt.Sprintf("deploy worker panic: %v", r)
				_ = s.updateDeployStatus(d.ID, d.Status, d.Error, d.StartedAt, d.EndedAt, d.ImageTag, d.PrevImage)
			}
		}
	}()

	// If already building this specific app/env/branch, retry later without
	// blocking a goroutine on a full queue.
	if _, loaded := s.building.LoadOrStore(lockKey, true); loaded {
		s.requeueDeployLater(job, 5*time.Second)
		return
	}
	defer s.building.Delete(lockKey)
	defer s.releaseHostPorts(appBaseContainerName(job.Req.App, job.Req.Env, job.Req.Branch))

	// Register a cancel func so the admin UI can abort an active build.
	buildCtx, buildCancel := context.WithCancel(context.Background())
	defer buildCancel()
	s.buildCancelsMu.Lock()
	s.buildCancels[job.ID] = buildCancel
	s.buildCancelsMu.Unlock()
	defer func() {
		s.buildCancelsMu.Lock()
		delete(s.buildCancels, job.ID)
		s.buildCancelsMu.Unlock()
	}()

	// Load deploy record (in-memory + db)
	s.mu.RLock()
	d = s.deploys[job.ID]
	s.mu.RUnlock()
	if d == nil {
		if dbd, err := s.getDeployFromDB(job.ID); err == nil {
			d = dbd
		}
	}
	if d == nil {
		return
	}

	// Pull missing config from persistent AppState
	state, _ := s.getAppState(req.App, req.Env, req.Branch)
	if state != nil {
		if req.RepoURL == "" {
			req.RepoURL = state.RepoURL
		}
		if req.GitToken == "" {
			token, err := s.decryptSecret(state.GitToken)
			if err != nil {
				failDeploy(s, d, err, "git token: "+err.Error())
				return
			}
			req.GitToken = token
		}
		if req.Mode == "" {
			req.Mode = state.Mode
		}
		if req.HostPort == 0 {
			req.HostPort = state.HostPort
			req.HostPortExplicit = state.HostPortExplicit
		} else if req.HostPort == state.HostPort {
			req.HostPortExplicit = req.HostPortExplicit || state.HostPortExplicit
		}
		if req.ServicePort == 0 {
			req.ServicePort = state.ServicePort
		}
		if req.PublicHost == "" {
			req.PublicHost = state.PublicHost
		}
		if req.TrafficMode == "" {
			req.TrafficMode = state.TrafficMode
		}
		// Auto-detect source if RepoURL is present but source isn't "sync"
		if req.Source == "" && req.RepoURL != "" {
			req.Source = "git"
		}
	}
	if req.GitToken == "" {
		req.GitToken = s.githubProjectToken(req.App)
	}
	engine := detectDefaultEngine()
	if req.Engine != "" {
		engine = firstNonEmptyEngine(req.Engine)
	} else if state != nil {
		engine = firstNonEmptyEngine(state.Engine)
	}
	constrainDeployRequestForEngine(engine, &req)
	s.applyLaneDefaultsToDeployRequest(&req)

	// Mark running
	now := time.Now()
	d.Status = StatusRunning
	d.StartedAt = &now
	_ = s.updateDeployStatus(d.ID, d.Status, "", d.StartedAt, nil, "", "")

	logf, _ := os.OpenFile(d.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if logf == nil {
		// last resort
		d.Status = StatusFailed
		end := time.Now()
		d.EndedAt = &end
		d.Error = "failed to open log file"
		_ = s.updateDeployStatus(d.ID, d.Status, d.Error, d.StartedAt, d.EndedAt, "", "")
		return
	}
	defer logf.Close()
	log := func(format string, args ...any) {
		fmt.Fprintf(logf, format+"\n", args...)
	}
	if state != nil && !state.Stopped && !job.Rollback {
		if err := checkImageEngine(engine, state.CurrentImage); err != nil {
			msg := fmt.Sprintf("this deploy uses %s but the lane is running an image built for the other engine; stop the lane, choose %s in settings, deploy, then start it (check \"engine\" in .relay.json)", engine, engine)
			log("%s", msg)
			failDeploy(s, d, err, msg)
			return
		}
	}
	if engine == EngineStation {
		if err := ensureStationReady(buildCtx, log); err != nil {
			log("[station] %v", err)
			failDeploy(s, d, err, err.Error())
			return
		}
	}
	if job.Rollback && !directMode(req.Mode) {
		s.assignPreviewHostPort(s.runtimeForEngine(engine), &req, state, log)
		s.resolvePortConflict(s.runtimeForEngine(engine), &req, log)
	}

	// Resolve workspace path.
	workspaceEnv := normalizeDeployEnv(string(req.WorkspaceEnv))
	workspaceBranch := strings.TrimSpace(req.WorkspaceBranch)
	if workspaceBranch == "" {
		workspaceEnv = req.Env
		workspaceBranch = req.Branch
	}
	workspace := filepath.Join(s.workspacesDir, fmt.Sprintf("%s__%s__%s", safe(req.App), safe(string(req.Env)), safe(req.Branch)))
	repoDir := s.workspaceRepoDir(req.App, workspaceEnv, workspaceBranch)
	if req.Source == "workspace" && !fileExists(repoDir) {
		failDeploy(s, d, fmt.Errorf("workspace not found"), fmt.Sprintf("workspace source %s/%s is not available on this server", workspaceEnv, workspaceBranch))
		return
	}
	if req.Source != "workspace" {
		mustMkdir(repoDir)
	}

	// If source is git, ensure repo is up to date
	if (req.Source == "git" || strings.TrimSpace(job.PromoteImage) != "") && req.RepoURL != "" {
		repoDir = filepath.Join(workspace, "repo")
		mustMkdir(repoDir)
		log("source is git: preparing repo from %s [%s]", req.RepoURL, req.Branch)

		// Build an authenticated clone URL if a git token is set. The token is
		// injected as the URL userinfo so git uses it for HTTPS auth without
		// needing a credential helper. req.RepoURL is kept clean for logs.
		cloneURL := req.RepoURL
		if req.GitToken != "" {
			if u, err := url.Parse(req.RepoURL); err == nil && (u.Scheme == "https" || u.Scheme == "http") {
				u.User = url.UserPassword("x-access-token", req.GitToken)
				cloneURL = u.String()
			}
		}

		if !fileExists(filepath.Join(repoDir, ".git")) {
			log("cloning repository...")
			_ = os.RemoveAll(repoDir)
			if err := runCmdLoggedCtx(buildCtx, workspace, logf, "git", "clone", "--depth", "1", "--branch", req.Branch, cloneURL, "repo"); err != nil {
				failDeploy(s, d, err, "git clone failed: "+err.Error())
				return
			}
		} else {
			log("updating existing repository...")
			if err := runCmdLoggedCtx(buildCtx, repoDir, logf, "git", "fetch", "--depth=1", "origin", req.Branch); err != nil {
				log("fetch failed, attempting clean clone: %v", err)
				_ = os.RemoveAll(repoDir)
				if err := runCmdLoggedCtx(buildCtx, workspace, logf, "git", "clone", "--depth", "1", "--branch", req.Branch, cloneURL, "repo"); err != nil {
					failDeploy(s, d, err, "git clone failed after retry: "+err.Error())
					return
				}
			} else {
				if err := runCmdLoggedCtx(buildCtx, repoDir, logf, "git", "reset", "--hard", "origin/"+req.Branch); err != nil {
					failDeploy(s, d, err, "git reset failed: "+err.Error())
					return
				}
			}
		}
	}
	if removedEnvFiles, scrubErr := scrubWorkspaceEnvFiles(repoDir); scrubErr != nil {
		log("warning: failed to sanitize workspace env files: %v", scrubErr)
	} else if removedEnvFiles > 0 {
		log("ignored %d workspace env file(s); use admin secrets instead", removedEnvFiles)
	}

	// If rollback: we only re-run container with previous image
	if job.Rollback {
		log("rollback requested -> image=%s", job.RollbackImage)
		state, _ := s.getAppState(req.App, req.Env, req.Branch)
		prevCurrent := ""
		prevPrevious := ""
		if state != nil {
			prevCurrent = state.CurrentImage
			prevPrevious = state.PreviousImage
		}
		rollbackEngine := firstNonEmptyEngine(func() string {
			if state != nil {
				return state.Engine
			}
			return engine
		}())
		if job.RollbackImage != prevCurrent && !directMode(req.Mode) {
			if port := s.imagePort(job.RollbackImage, req.ServicePort); port != req.ServicePort {
				log("rollback image last ran on port %d; using it instead of %d", port, req.ServicePort)
				req.ServicePort = port
			}
		}
		// Do not tear down the currently-serving lane before the rollback image
		// is ready. A rollback is still a blue/green deployment: if its image
		// cannot start, the version users had must remain available.
		extraEnv := map[string]string{}
		networkName := ""
		if rollbackEngine == EngineDocker {
			// Generated connection URLs are not lane secrets. Without them the
			// rolled-back or scaled app would start with no database.
			services, err := s.resolveCompanionSpecs(req.App, req.Env, req.Branch, repoDir)
			if err == nil && len(services) > 0 {
				companions, err := s.orchestrateCompanions(log, req.App, req.Env, req.Branch, services, false, true, companionFailureFatal)
				if err != nil {
					failDeploy(s, d, err, "companion failed to start: "+err.Error())
					return
				}
				networkName = companions.NetworkName
				for key, value := range companions.Environment {
					extraEnv[key] = value
				}
			}
		}
		if _, err := s.mergeLaneSecretsIntoEnv(req.App, req.Env, req.Branch, extraEnv, log); err != nil {
			failDeploy(s, d, err, err.Error())
			return
		}
		var runErr error
		if rollbackEngine == EngineStation {
			runErr = s.runStationApp(log, req, job.RollbackImage, extraEnv)
		} else {
			runErr = s.swapContainer(log, req, job.RollbackImage, networkName, extraEnv)
		}
		if runErr != nil {
			end := time.Now()
			d.Status = StatusFailed
			d.EndedAt = &end
			d.Error = runErr.Error()
			_ = s.updateDeployStatus(d.ID, d.Status, d.Error, d.StartedAt, d.EndedAt, "", "")
			return
		}

		if job.PreserveHistory && prevCurrent == job.RollbackImage {
			prevCurrent = prevPrevious
		}
		end := time.Now()
		d.Status = StatusSuccess
		d.EndedAt = &end
		d.ImageTag = job.RollbackImage
		d.PrevImage = prevCurrent
		_ = s.updateDeployStatus(d.ID, d.Status, "", d.StartedAt, d.EndedAt, d.ImageTag, d.PrevImage)
		latestState, _ := s.getAppState(req.App, req.Env, req.Branch)
		if latestState == nil {
			latestState = state
		}
		nextState := buildRollbackLaneState(rollbackLaneTransition{
			Request:       req,
			Current:       latestState,
			Engine:        rollbackEngine,
			CurrentImage:  job.RollbackImage,
			PreviousImage: prevCurrent,
			ActiveSlotFallback: s.currentActiveSlotWithRuntime(
				s.runtimeForEngine(rollbackEngine),
				req.App,
				req.Env,
				req.Branch,
				latestState,
			),
		})
		s.constrainAppState(nextState)
		s.refreshLaneExpiry(nextState, time.Now())
		_ = s.saveAppState(nextState)
		if err := s.pruneRuntimeArtifacts(rollbackEngine, req.App, req.Env, req.Branch, job.RollbackImage, prevCurrent); err != nil {
			log("warning: image prune failed after rollback: %v", err)
		} else if prevPrevious != "" && prevPrevious != job.RollbackImage && prevPrevious != prevCurrent {
			log("removed superseded backup image(s) for %s/%s/%s", req.App, req.Env, req.Branch)
		}
		return
	}

	// Detect relay.config.json (optional)
	var cfg *RelayConfig
	if c, err := readRelayConfig(repoDir); err == nil {
		cfg = c
	} else if !os.IsNotExist(err) {
		failDeploy(s, d, err, "invalid relay.config.json: "+err.Error())
		return
	}
	if cfg != nil {
		req.BuildCmd = firstNonEmpty(req.BuildCmd, cfg.BuildCmd)
		req.InstallCmd = firstNonEmpty(req.InstallCmd, cfg.InstallCmd)
		req.StartCmd = firstNonEmpty(req.StartCmd, cfg.StartCmd)
	}
	if cfg != nil && strings.TrimSpace(cfg.ReadinessPath) != "" {
		path, pathErr := normalizeReadinessPath(cfg.ReadinessPath)
		if pathErr != nil {
			failDeploy(s, d, pathErr, pathErr.Error())
			return
		}
		req.ReadinessPath = path
	}

	if err := s.switchLaneMode(log, &req, job.Req, cfg, state); err != nil {
		failDeploy(s, d, err, err.Error())
		return
	}
	if err := s.configureService(&req, job.Req, cfg, state, engine); err != nil {
		failDeploy(s, d, err, err.Error())
		return
	}
	if !directMode(req.Mode) {
		s.assignPreviewHostPort(s.runtimeForEngine(engine), &req, state, log)
		s.resolvePortConflict(s.runtimeForEngine(engine), &req, log)
	} else {
		log("service mode: %s (no HTTP routing)", req.Mode)
	}
	effectiveProjectRoot := ""
	effectiveBuildContext := ""
	effectiveDockerfile := ""
	if state != nil {
		effectiveProjectRoot = strings.TrimSpace(state.ProjectRoot)
		effectiveBuildContext = strings.TrimSpace(state.BuildContext)
		effectiveDockerfile = strings.TrimSpace(state.Dockerfile)
	}
	if effectiveProjectRoot == "" && cfg != nil {
		effectiveProjectRoot = strings.TrimSpace(cfg.ProjectRoot)
	}
	if effectiveBuildContext == "" && cfg != nil {
		effectiveBuildContext = strings.TrimSpace(cfg.BuildContext)
	}
	if effectiveDockerfile == "" && cfg != nil {
		effectiveDockerfile = strings.TrimSpace(cfg.Dockerfile)
	}

	var pack Buildpack
	var matchedNames []string
	autoRoot := effectiveProjectRoot == "" && (effectiveBuildContext == "" || effectiveBuildContext == ".") && effectiveDockerfile == "" && (cfg == nil || cfg.Kind == "" || cfg.Kind == "auto")
	if autoRoot && len(candidateDockerfiles(repoDir)) == 0 {
		pack, matchedNames = chooseBuildpack(repoDir, s.buildpacks, cfg)
		if pack == nil || (pack.Name() == "node-generic" && plainNodeManifest(repoDir)) {
			inferred, rootErr := discoverAppRoot(repoDir, s.buildpacks)
			if rootErr != nil {
				failDeploy(s, d, rootErr, rootErr.Error())
				return
			}
			if inferred != "" {
				pack = nil
				effectiveProjectRoot = inferred
				effectiveBuildContext = ""
				log("detected project root: %s", inferred)
			}
		}
	}
	projectRootDir, _, err := resolveRepoRelativePath(repoDir, effectiveProjectRoot)
	if err != nil {
		end := time.Now()
		d.Status = StatusFailed
		d.EndedAt = &end
		d.Error = "invalid project_root: " + err.Error()
		_ = s.updateDeployStatus(d.ID, d.Status, d.Error, d.StartedAt, d.EndedAt, "", "")
		return
	}
	buildContextDir := projectRootDir
	if effectiveBuildContext != "" {
		buildContextDir, _, err = resolveRepoRelativePath(repoDir, effectiveBuildContext)
		if err != nil {
			end := time.Now()
			d.Status = StatusFailed
			d.EndedAt = &end
			d.Error = "invalid build_context: " + err.Error()
			_ = s.updateDeployStatus(d.ID, d.Status, d.Error, d.StartedAt, d.EndedAt, "", "")
			return
		}
	}

	// If the repo supplies a Dockerfile (explicitly in relay.config.json or
	// directly in the selected app root/build context), treat it as the source of truth and bypass
	// buildpack detection.
	var plan BuildPlan
	customDockerfile := ""
	if effectiveDockerfile != "" {
		customDockerfile = effectiveDockerfile
	} else if candidates := candidateDockerfiles(projectRootDir); len(candidates) > 0 {
		customDockerfile, _ = filepath.Rel(repoDir, candidates[0])
	} else {
		if pack == nil {
			pack, matchedNames = chooseBuildpack(projectRootDir, s.buildpacks, cfg)
		}
		if pack == nil && effectiveProjectRoot == "" && (cfg == nil || cfg.Kind == "") {
			customDockerfile = detectUserDockerfile(repoDir, projectRootDir, buildContextDir)
		}
	}
	if customDockerfile != "" {
		cfgServicePort := 0
		cfgBuildImage := ""
		cfgRunImage := ""
		cfgInstallCmd := ""
		cfgBuildCmd := ""
		cfgStartCmd := ""
		if cfg != nil {
			cfgServicePort = cfg.ServicePort
			cfgBuildImage = cfgStr(cfg, "BuildImage")
			cfgRunImage = cfgStr(cfg, "RunImage")
			cfgInstallCmd = cfg.InstallCmd
			cfgBuildCmd = cfg.BuildCmd
			cfgStartCmd = cfg.StartCmd
		}
		// Resolve dockerfile path and ensure it's inside repoDir
		df := customDockerfile
		if !filepath.IsAbs(df) {
			df = filepath.Join(repoDir, df)
		}
		absDF, err := filepath.Abs(df)
		if err != nil {
			end := time.Now()
			d.Status = StatusFailed
			d.EndedAt = &end
			d.Error = "invalid dockerfile path: " + err.Error()
			_ = s.updateDeployStatus(d.ID, d.Status, d.Error, d.StartedAt, d.EndedAt, "", "")
			return
		}
		absRepo, _ := filepath.Abs(repoDir)
		rel, err := filepath.Rel(absRepo, absDF)
		if err != nil || strings.HasPrefix(rel, "..") {
			end := time.Now()
			d.Status = StatusFailed
			d.EndedAt = &end
			d.Error = "dockerfile must be inside the repo directory"
			_ = s.updateDeployStatus(d.ID, d.Status, d.Error, d.StartedAt, d.EndedAt, "", "")
			return
		}
		// Create a minimal plan using cfg values; we will not write Dockerfile (user provided it)
		plan = BuildPlan{
			Kind:            "custom-dockerfile",
			ServicePort:     firstNonZero(req.ServicePort, cfgServicePort),
			BuildImage:      firstNonEmpty(cfgBuildImage, ""),
			RunImage:        firstNonEmpty(cfgRunImage, ""),
			InstallCmd:      firstNonEmpty(cfgInstallCmd, req.InstallCmd),
			BuildCmd:        firstNonEmpty(cfgBuildCmd, req.BuildCmd),
			StartCmd:        firstNonEmpty(cfgStartCmd, req.StartCmd),
			WriteDockerfile: nil,
			Verify:          nil,
		}
	} else {

		if len(matchedNames) > 1 {
			log("warning: %d buildpacks matched (%s) — selected %q by priority order; set \"kind\" in relay.config.json to pin this explicitly if that's wrong", len(matchedNames), strings.Join(matchedNames, ", "), pack.Name())
		}
		if pack == nil {
			end := time.Now()
			d.Status = StatusFailed
			d.EndedAt = &end
			d.Error = "no buildpack matched. Set project_root or kind in relay.config.json." + monorepoSubdirHint(projectRootDir, s.buildpacks, cfg)
			if cfg != nil && cfg.Kind != "" && cfg.Kind != "auto" {
				d.Error = "unknown buildpack kind: " + cfg.Kind
			}
			_ = s.updateDeployStatus(d.ID, d.Status, d.Error, d.StartedAt, d.EndedAt, "", "")
			return
		}

		log("selected buildpack: %s", pack.Name())

		var err error
		planReq := req
		planReq.Engine = engine
		plan, err = pack.Plan(planReq, projectRootDir, cfg)
		if err != nil {
			end := time.Now()
			d.Status = StatusFailed
			d.EndedAt = &end
			d.Error = "plan error: " + err.Error()
			_ = s.updateDeployStatus(d.ID, d.Status, d.Error, d.StartedAt, d.EndedAt, "", "")
			return
		}
		if plan.Kind == "next-classic" {
			log("optimization hint: enable output: \"standalone\" in next.config.* for a smaller runtime image and faster deploys")
		}
	}

	// Merge service port: request wins, then config, then plan default
	if req.ServicePort != 0 {
		plan.ServicePort = req.ServicePort
	} else if cfg != nil && cfg.ServicePort != 0 {
		plan.ServicePort = cfg.ServicePort
	}

	// Generate dockerfile (unless plan says not to)
	if plan.WriteDockerfile != nil {
		if err := plan.WriteDockerfile(projectRootDir); err != nil {
			end := time.Now()
			d.Status = StatusFailed
			d.EndedAt = &end
			d.Error = "dockerfile error: " + err.Error()
			_ = s.updateDeployStatus(d.ID, d.Status, d.Error, d.StartedAt, d.EndedAt, "", "")
			return
		}
		defer cleanupGeneratedBuildpackFiles(projectRootDir)
	}

	dockerfilePath := filepath.Join(projectRootDir, "Dockerfile")
	if customDockerfile != "" {
		dockerfilePath = customDockerfile
		if !filepath.IsAbs(dockerfilePath) {
			dockerfilePath = filepath.Join(repoDir, dockerfilePath)
		}
	}

	buildEnv := map[string]string{}
	buildSecretCount := 0
	if engine != EngineStation && plan.Kind != "coturn" {
		buildSecretCount, err = s.mergeLaneSecretsIntoEnv(req.App, req.Env, req.Branch, buildEnv, log)
		if err != nil {
			failDeploy(s, d, err, err.Error())
			return
		}
	}
	buildEnvB64 := encodeBuildEnvArgValue(buildEnv)
	buildEnvScriptText := buildEnvScript(buildEnv)
	if buildSecretCount > 0 {
		log("build env: injected %d lane secret(s) into build steps", buildSecretCount)
	}

	repoHash := buildInputFingerprint(buildContextDir, buildEnv)
	artifactRef := ""
	reusedArtifact := false
	if strings.TrimSpace(job.PromoteImage) != "" {
		artifactRef = strings.TrimSpace(job.PromoteImage)
		reusedArtifact = true
		repoHash = "" // the image was not built from this lane's workspace
		log("promotion requested: reusing artifact %s", artifactRef)
	} else if s.canReuseRuntimeArtifact(state, engine, repoHash) {
		artifactRef = state.CurrentImage
		reusedArtifact = true
		log("build reuse: unchanged build inputs; reusing %s", artifactRef)
	} else if engine == EngineStation {
		artifactRef = stationSnapshotName(req.App, req.Env, req.Branch, d.ID)
		log("station build starting...")
		stationDockerfilePath, cleanupBuildDockerfile, err := prepareBuildDockerfileWithEnv(buildContextDir, dockerfilePath, buildEnvB64, true)
		if err != nil {
			end := time.Now()
			d.Status = StatusFailed
			d.EndedAt = &end
			d.Error = "station build prep failed: " + err.Error()
			_ = s.updateDeployStatus(d.ID, d.Status, d.Error, d.StartedAt, d.EndedAt, "", "")
			return
		}
		defer cleanupBuildDockerfile()
		if _, err := s.buildStationSnapshot(buildCtx, buildContextDir, stationDockerfilePath, artifactRef, logf); err != nil {
			end := time.Now()
			d.Status = StatusFailed
			d.EndedAt = &end
			d.Error = "station build failed: " + err.Error()
			_ = s.updateDeployStatus(d.ID, d.Status, d.Error, d.StartedAt, d.EndedAt, "", "")
			return
		}
	} else {
		// Build step. If relay.config.json specified a Dockerfile path,
		// pass it to the build so advanced users can provide custom files.

		// Pre-build disk check: if available space is below 2 GB, trigger an
		// immediate housekeeping pass before the build fills the disk. Docker
		// image layers can quietly consume tens of GB without an explicit prune,
		// and a full disk turns a successful build into a hard failure.
		if avail := diskAvailableMB(s.dataDir); avail > 0 && avail < 2048 {
			log("pre-build: only %d MB disk available — running housekeeping pass", avail)
			s.pruneDeployImages()
			// BuildKit build cache is the largest silent consumer and is not
			// touched by image pruning. Try a bounded prune (keeps the newest
			// RELAY_BUILD_CACHE_KEEP_GB) first — that's usually enough to clear
			// the low-disk condition without throwing away cache that would
			// otherwise make the next build of the SAME app fast. Only fall
			// back to wiping the entire cache if that wasn't enough.
			s.pruneBuildCache(false)
			if after := diskAvailableMB(s.dataDir); after == 0 || after < 2048 {
				s.pruneBuildCache(true)
			}
			if after := diskAvailableMB(s.dataDir); after > 0 {
				log("pre-build: %d MB available after prune", after)
			}
		}

		log("docker build starting...")
		if total := hostTotalMemMB(); total > 0 && total <= 2200 && hostSwapTotalMB() == 0 {
			// Last-chance swap provisioning: covers hosts where startup ran
			// before the operator fixed permissions or where the swapfile
			// was removed since. Failures are remembered, so this does not
			// redo expensive work on every build.
			swapErr := maybeEnableAutoSwap()
			if swapMB := hostSwapTotalMB(); swapMB > 0 {
				log("auto-swap: %d MB of swap active before build", swapMB)
			} else {
				if swapErr != nil {
					log("auto-swap: %v", swapErr)
				}
				// Wording must not contain the literal "(Turbopack)" — the
				// OOM hint below greps this same log for that marker.
				log("warning: host has %d MB RAM and no swap — Node build heap is capped at %s MB, but native bundler memory ignores that cap and can be OOM-killed", total, nodeBuildHeapMB())
				log("hint: add a 2 GB swapfile to make OOM kills effectively impossible: fallocate -l 2G /swapfile && chmod 600 /swapfile && mkswap /swapfile && swapon /swapfile")
			}
		}

		artifactRef = fmt.Sprintf("relay/%s:%s-%s-%s",
			safe(req.App),
			safe(string(req.Env)),
			safe(req.Branch),
			d.ID,
		)

		buildDockerfilePath := ""
		if customDockerfile != "" {
			buildDockerfilePath = dockerfilePath
		}
		wrappedDockerfilePath, cleanupBuildDockerfile := buildDockerfilePath, func() {}
		var buildArgs, buildSecrets map[string]string
		if buildEnvScriptText != "" {
			secretFile, cleanupSecret, secretErr := writeBuildSecretFile(buildEnvScriptText)
			if secretErr == nil {
				defer cleanupSecret()
				wrappedDockerfilePath, cleanupBuildDockerfile, err = prepareBuildDockerfileWithSecret(buildContextDir, buildDockerfilePath)
				buildArgs = map[string]string{relayBuildEnvRevArg: buildEnvRevision(buildEnvScriptText, s.buildEnvRevisionKey())}
				buildSecrets = map[string]string{relayBuildSecretID: secretFile}
			} else {
				err = secretErr
			}
		}
		if err != nil {
			end := time.Now()
			d.Status = StatusFailed
			d.EndedAt = &end
			d.Error = "docker build prep failed: " + err.Error()
			_ = s.updateDeployStatus(d.ID, d.Status, d.Error, d.StartedAt, d.EndedAt, "", "")
			return
		}
		defer cleanupBuildDockerfile()
		buildStartedAt := time.Now()
		buildErr := s.runtime.Build(buildCtx, artifactRef, buildContextDir, wrappedDockerfilePath, buildArgs, buildSecrets, logf, plan.Kind)
		if buildErr != nil && buildCtx.Err() != nil {
			log("deploy cancelled")
			failDeploy(s, d, buildErr, "deploy cancelled")
			return
		}
		log("docker build finished in %s", time.Since(buildStartedAt).Round(time.Millisecond))
		if buildErr != nil {
			end := time.Now()
			d.Status = StatusFailed
			d.EndedAt = &end
			errMsg := buildErr.Error()
			if strings.Contains(strings.ToLower(errMsg), "no space left on device") {
				log("build host out of disk space — reclaiming build cache and dangling images so the next deploy can proceed")
				s.pruneDeployImages()
				s.pruneBuildCache(true)
				if after := diskAvailableMB(s.dataDir); after > 0 {
					log("post-failure prune: %d MB disk available now — retry the deploy", after)
				}
			}
			if deployLogLooksLikeOOMKill(d.LogPath, errMsg) {
				heapMB := nodeBuildHeapMB()
				log("hint: build exited 137/SIGKILL. This is usually the kernel or Docker killing the build for memory pressure.")
				log("hint: Relay caps Node build heap at %s MB by default; lower RELAY_NODE_BUILD_HEAP_MB or add swap/use a larger host if Next still gets killed.", heapMB)
				// "(Turbopack)" is Next's own banner ("▲ Next.js 16.x (Turbopack)").
				// Matching the parenthesized form avoids false positives from
				// relayd's own warning lines in the same log.
				if tail, _ := readFileTail(d.LogPath, 256*1024); strings.Contains(tail, "(Turbopack)") {
					// Turbopack allocates in a native Rust binary outside the
					// V8 heap, so NODE_OPTIONS caps cannot bound it.
					log("hint: this build uses Next's Turbopack engine, whose native memory ignores Node heap caps. Swap is the reliable fix (relayd enables it automatically on small hosts when running as root), or build with `next build --webpack`.")
				}
				if hostSwapTotalMB() == 0 {
					log("hint: this host has no swap configured — see docs/small-host-memory.md")
				}
				errMsg = "build process killed with exit 137 (likely out of memory): " + errMsg
			}
			d.Error = "docker build failed: " + errMsg
			_ = s.updateDeployStatus(d.ID, d.Status, d.Error, d.StartedAt, d.EndedAt, "", "")
			return
		}
	}

	// Verify hook
	if plan.Verify != nil {
		if err := plan.Verify(repoDir); err != nil {
			end := time.Now()
			d.Status = StatusFailed
			d.EndedAt = &end
			d.Error = "verify failed: " + err.Error()
			_ = s.updateDeployStatus(d.ID, d.Status, d.Error, d.StartedAt, d.EndedAt, "", "")
			return
		}
	}

	if strings.TrimSpace(job.PromoteImage) == "" {
		// Later starts, rollbacks and promotions of this image reuse the check.
		if err := s.saveImageReadiness(artifactRef, req.ReadinessPath); err != nil {
			failDeploy(s, d, err, "save readiness path: "+err.Error())
			return
		}
	} else if path, known := s.recordedImageReadiness(artifactRef); known && !directMode(req.Mode) {
		req.ReadinessPath = path
	}

	prev := state
	appStopped := prev != nil && prev.Stopped

	networkName := ""
	extraEnv := map[string]string{}
	desiredServices, _ := s.resolveCompanionSpecs(req.App, req.Env, req.Branch, repoDir)

	desiredMap := map[string]ServiceConfig{}
	if req.ServicePort == 0 {
		req.ServicePort = plan.ServicePort
	}
	if req.PublicHost == "" && !directMode(req.Mode) {
		if host := s.autoPreviewHostFull(req.Env, req.App, req.Branch, req.PublicHost); host != "" {
			req.PublicHost = host
			req.Mode = "traefik"
			log("auto lane URL: %s", host)
		}
	}

	if engine == EngineDocker {
		if appStopped {
			for _, service := range desiredServices {
				service.Stopped = true
				desiredMap[service.Name] = service
			}
			log("app lane is kept offline; deploy will build and update the saved image without starting containers")
			s.reconcileProjectServices(log, req.App, req.Env, req.Branch, desiredMap)
		} else {
			if err := s.clearStationLane(req.App, req.Env, req.Branch); err != nil {
				failDeploy(s, d, err, "stop the lane's Station containers: "+err.Error())
				return
			}
			policy := companionFailureWarning
			if req.RequireCompanions {
				policy = companionFailureFatal
			}
			companions, companionErr := s.orchestrateCompanions(
				log,
				req.App,
				req.Env,
				req.Branch,
				desiredServices,
				false,
				true,
				policy,
			)
			if companionErr != nil {
				log("companion startup failed: %v", companionErr)
				failDeploy(s, d, companionErr, "required companion failed to start")
				return
			}
			networkName = companions.NetworkName
			for key, value := range companions.Environment {
				extraEnv[key] = value
			}
		}
		runtimeSecretCount, err := s.mergeLaneSecretsIntoEnv(req.App, req.Env, req.Branch, extraEnv, log)
		if err != nil {
			failDeploy(s, d, err, err.Error())
			return
		}
		if runtimeSecretCount > 0 {
			log("runtime env: injected %d lane secret(s) into containers", runtimeSecretCount)
		}

		if req.Variant != "" {
			if appStopped {
				failDeploy(s, d, fmt.Errorf("lane stopped"), "start the lane before deploying a variant")
				return
			}
			v, err := s.deployVariant(log, req, artifactRef, networkName, extraEnv)
			if err != nil {
				failDeploy(s, d, err, "variant deploy failed: "+err.Error())
				return
			}
			// A variant never becomes the lane's current image, so lane state,
			// rollback targets and image pruning are deliberately left alone.
			end := time.Now()
			d.Status = StatusSuccess
			d.EndedAt = &end
			d.ImageTag = artifactRef
			_ = s.updateDeployStatus(d.ID, d.Status, "", d.StartedAt, d.EndedAt, d.ImageTag, "")
			s.auditLog(firstNonEmpty(req.DeployedBy, "relay"), "variant.deploy", req.App, fmt.Sprintf("env=%s branch=%s variant=%s weight=%.2f deploy=%s", req.Env, req.Branch, v.Name, v.Weight, d.ID))
			s.broadcastSnapshot()
			return
		}
		if replicas := firstNonZero(req.Replicas, configReplicas(cfg)); replicas > 0 {
			if replicas != s.laneReplicas(req.App, req.Env, req.Branch) {
				log("replicas: running %d container(s) for this release", normalizeReplicaCount(replicas))
			}
			_ = s.setLaneReplicas(req.App, req.Env, req.Branch, replicas)
		}
		if !appStopped {
			if cfg != nil {
				req.stationVolumes = cfg.Volumes
			}
			if err := s.swapContainer(log, req, artifactRef, networkName, extraEnv); err != nil {
				end := time.Now()
				d.Status = StatusFailed
				d.EndedAt = &end
				d.Error = "run failed: " + err.Error()
				_ = s.updateDeployStatus(d.ID, d.Status, d.Error, d.StartedAt, d.EndedAt, "", "")
				return
			}
		}
	} else {
		if req.Variant != "" {
			failDeploy(s, d, fmt.Errorf("unsupported engine"), "variants require the docker engine")
			return
		}
		if prev != nil && firstNonEmptyEngine(prev.Engine) == EngineDocker && prev.CurrentImage != "" && !prev.Stopped {
			failDeploy(s, d, nil, "stop the Docker lane before switching engines")
			return
		}
		if cfg != nil && len(cfg.Volumes) > 0 {
			req.stationVolumes = cfg.Volumes
		}
		if n := firstNonZero(req.Replicas, configReplicas(cfg)); n > 0 {
			if err := s.setLaneReplicas(req.App, req.Env, req.Branch, n); err != nil {
				failDeploy(s, d, err, "save Station replicas")
				return
			}
		}
		runtimeSecretCount, err := s.mergeLaneSecretsIntoEnv(req.App, req.Env, req.Branch, extraEnv, log)
		if err != nil {
			failDeploy(s, d, err, err.Error())
			return
		}
		if runtimeSecretCount > 0 {
			log("runtime env: injected %d lane secret(s) into containers", runtimeSecretCount)
		}
		if !appStopped {
			req.stationServices = desiredServices
			if err := s.runStationApp(log, req, artifactRef, extraEnv); err != nil {
				end := time.Now()
				d.Status = StatusFailed
				d.EndedAt = &end
				d.Error = "run failed: " + err.Error()
				_ = s.updateDeployStatus(d.ID, d.Status, d.Error, d.StartedAt, d.EndedAt, "", "")
				return
			}
		}
		if current, err := s.getAppState(req.App, req.Env, req.Branch); err == nil && current != nil {
			req.TrafficMode = current.TrafficMode
			if !directMode(req.Mode) {
				req.PublicHost = current.PublicHost
			}
		}
	}

	// Persist app state + deploy success
	prevImg := previousDeployImage(prev, artifactRef, reusedArtifact)
	currentState, _ := s.getAppState(req.App, req.Env, req.Branch)
	var configuredVolumes []string
	if cfg != nil {
		configuredVolumes = cfg.Volumes
	}
	nextState := buildSuccessfulLaneState(successfulLaneTransition{
		Request:           req,
		Current:           currentState,
		Previous:          prev,
		Engine:            engine,
		BuildpackKind:     plan.Kind,
		CurrentImage:      artifactRef,
		PreviousImage:     prevImg,
		RepoHash:          repoHash,
		ConfiguredVolumes: configuredVolumes,
		ActiveSlotFallback: s.currentActiveSlotWithRuntime(
			s.runtimeForEngine(engine),
			req.App,
			req.Env,
			req.Branch,
			prev,
		),
		DeployID: d.ID,
		Stopped:  appStopped,
	})
	s.constrainAppState(nextState)
	s.refreshLaneExpiry(nextState, time.Now())
	_ = s.saveAppState(nextState)

	end := time.Now()
	d.Status = StatusSuccess
	d.EndedAt = &end
	d.ImageTag = artifactRef
	d.PrevImage = prevImg
	_ = s.updateDeployStatus(d.ID, d.Status, "", d.StartedAt, d.EndedAt, d.ImageTag, d.PrevImage)

	// Store a preview URL on the deploy record so the dashboard can show it
	// without guessing the host port.
	if !appStopped && req.PublicHost != "" {
		d.PreviewURL = "https://" + req.PublicHost
	} else if !appStopped && firstNonEmpty(req.Mode, "port") == "port" {
		hostPort := firstNonZero(req.HostPort, defaultHostPort(req.Env))
		if hostPort > 0 {
			d.PreviewURL = fmt.Sprintf("http://127.0.0.1:%d", hostPort)
		}
	}
	if d.PreviewURL != "" {
		_ = s.setDeployPreviewURL(d.ID, d.PreviewURL)
		log("preview URL: %s", d.PreviewURL)
	}

	keepArtifacts := []string{artifactRef}
	if prevImg != "" && prevImg != artifactRef {
		keepArtifacts = append(keepArtifacts, prevImg)
	}
	if err := s.pruneRuntimeArtifacts(engine, req.App, req.Env, req.Branch, keepArtifacts...); err != nil {
		log("warning: image prune failed: %v", err)
	}

	// Cleanup hook
	if plan.Cleanup != nil {
		_ = plan.Cleanup(projectRootDir)
	}

	// Refresh global domain proxy after every successful deploy
	go func() {
		if err := s.ensureGlobalProxy(); err != nil {
			log("global proxy update: %v", err)
		}
	}()

	log("deploy success. image=%s", artifactRef)
}

func (s *Server) requeueDeployLater(job DeployJob, delay time.Duration) {
	// One goroutine per requeue attempt; retries up to 10 times with the same
	// delay before giving up. The old recursive time.AfterFunc approach spawned
	// a new timer on every queue-full check — creating an unbounded chain of
	// goroutines if the queue stayed saturated for a long time.
	go func() {
		for attempt := 0; attempt < 10; attempt++ {
			time.Sleep(delay)
			select {
			case s.queue <- job:
				return
			default:
			}
		}
		fmt.Printf("deploy %s: requeue abandoned after 10 attempts — queue saturated\n", job.ID)
	}()
}

func (s *Server) workspaceRepoDir(app string, env DeployEnv, branch string) string {
	return filepath.Join(s.workspacesDir, fmt.Sprintf("%s__%s__%s", safe(app), safe(string(env)), safe(branch)), "repo")
}

func appBaseContainerName(app string, env DeployEnv, branch string) string {
	return fmt.Sprintf("relay__%s__%s__%s", safe(app), safe(string(env)), safe(branch))
}

func appSlotContainerName(app string, env DeployEnv, branch string, slot string) string {
	return appBaseContainerName(app, env, branch) + "__" + normalizeActiveSlot(firstNonEmpty(slot, "blue"))
}

func appNetworkName(app string, env DeployEnv, branch string) string {
	return fmt.Sprintf("relay-%s-%s-%s", safe(app), safe(string(env)), safe(branch))
}

func normalizeActiveSlot(slot string) string {
	switch strings.ToLower(strings.TrimSpace(slot)) {
	case "blue":
		return "blue"
	case "green":
		return "green"
	default:
		return ""
	}
}

func normalizeTrafficMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "session":
		return "session"
	case "canary":
		return "canary"
	case "edge":
		return "edge"
	default:
		return ""
	}
}

func nextActiveSlot(slot string) string {
	if normalizeActiveSlot(slot) == "blue" {
		return "green"
	}
	return "blue"
}

func dockerPath(p string) string {
	return filepath.ToSlash(filepath.Clean(p))
}

func logRuntimeContainerDiagnostics(runtime ContainerRuntime, log func(string, ...any), name string) (cause error) {
	if log == nil {
		return nil
	}
	if _, ok := runtime.(*StationRuntime); ok {
		if rec, _ := latestStationContainerByApp(name); rec != nil {
			log("container %s: pid=%d running=%v port=%d", name, rec.PID, stationContainerRunning(rec), rec.Port)
		} else {
			log("container %s: no record found in state dir", name)
		}
		if path := stationRuntimeLogPath(name); path != "" {
			if data, readErr := os.ReadFile(path); readErr == nil {
				if len(data) == 0 {
					log("container log is empty")
				} else {
					if len(data) > 4096 {
						data = data[len(data)-4096:]
					}
					log("container output:\n%s", strings.TrimSpace(string(data)))
				}
			} else {
				log("container log unreadable: %v", readErr)
			}
		} else {
			log("container log not found (no state record?)")
		}
		return
	}
	if _, ok := runtime.(*DockerRuntime); ok {
		state, stateErr := exec.Command("docker", "inspect", "--format", "{{json .State}}", name).CombinedOutput()
		if stateErr != nil {
			log("container %s inspect failed: %v (%s)", name, stateErr, strings.TrimSpace(string(state)))
		} else {
			log("container %s state: %s", name, strings.TrimSpace(string(state)))
		}
		logs, logsErr := exec.Command("docker", "logs", "--tail", "200", name).CombinedOutput()
		if logsErr != nil {
			log("container %s logs unavailable: %v (%s)", name, logsErr, strings.TrimSpace(string(logs)))
		} else if trimmed := strings.TrimSpace(string(logs)); trimmed != "" {
			log("container output:\n%s", trimmed)
			cause = databaseStartupError(trimmed)
		} else {
			log("container log is empty")
		}
	}
	return cause
}

func databaseStartupError(output string) error {
	if strings.Contains(output, "SQLSTATE 28P01") {
		return fmt.Errorf("PostgreSQL rejected the app credentials (SQLSTATE 28P01). Check DATABASE_URL and companion URL overrides against the existing database role. Changing POSTGRES_PASSWORD does not update an initialized volume")
	}
	return nil
}

func (s *Server) waitForRuntimeContainerReady(runtime ContainerRuntime, log func(string, ...any), name string, port int, timeout time.Duration) error {
	return s.waitForRuntimeContainerReadyOnPath(runtime, log, name, port, timeout, "")
}

func (s *Server) waitForRuntimeContainerReadyOnPath(runtime ContainerRuntime, log func(string, ...any), name string, port int, timeout time.Duration, readinessPath string) error {
	port = firstNonZero(port, 3000)
	deadline := time.Now().Add(timeout)
	if log != nil {
		log("checking readiness for %s on port %d (timeout %s)", name, port, timeout)
	}
	if _, station := runtime.(*StationRuntime); station {
		if done, err := stationWaitReadyViaDaemon(log, name, port, time.Until(deadline), readinessPath); done {
			return err
		}
	}
	for attempts := 0; time.Now().Before(deadline); attempts++ {
		if _, station := runtime.(*StationRuntime); station {
			rec, err := latestStationContainerByApp(name)
			if err == nil && rec != nil && stationEndpointReady(rec, port, readinessPath) {
				return nil
			}
			time.Sleep(stationProbeDelay(attempts))
			continue
		}
		if runtime.IsRunning(name) {
			if hostPort := runtime.PublishedPort(name, port); hostPort > 0 {
				if runtimeHTTPReadyOnPath(net.JoinHostPort("127.0.0.1", strconv.Itoa(hostPort)), readinessPath) {
					return nil
				}
			}
			if ip := runtime.ContainerIP(name); ip != "" {
				if runtimeHTTPReadyOnPath(net.JoinHostPort(ip, strconv.Itoa(port)), readinessPath) {
					return nil
				}
			}
		} else if attempts > 0 && runtime.ContainerExists(name) {
			if log != nil {
				log("container %s exited before becoming ready", name)
			}
			if err := logRuntimeContainerDiagnostics(runtime, log, name); err != nil {
				return err
			}
			return fmt.Errorf("container %s exited before becoming ready on port %d", name, port)
		}
		// Docker reports Running=true even during a restart loop.
		if _, docker := runtime.(*DockerRuntime); docker && attempts > 0 && attempts%10 == 0 {
			if state := dockerInspectState(name); state != nil && state.Status == "restarting" {
				if output, err := exec.Command("docker", "logs", "--tail", "40", name).CombinedOutput(); err == nil && strings.Count(string(output), "SQLSTATE 28P01") >= 2 {
					return databaseStartupError(string(output))
				}
			}
		}
		if log != nil && attempts > 0 && attempts%10 == 0 {
			log("waiting for %s to accept traffic on port %d", name, port)
		}
		time.Sleep(500 * time.Millisecond)
	}
	// Timed out — collect diagnostics so the deploy log shows what happened.
	if log != nil {
		if _, ok := runtime.(*StationRuntime); ok {
			if rec, _ := latestStationContainerByApp(name); rec != nil {
				log("container %s: pid=%d running=%v port=%d", name, rec.PID, stationContainerRunning(rec), rec.Port)
			} else {
				log("container %s: no record found in state dir", name)
			}
			if path := stationRuntimeLogPath(name); path != "" {
				if data, readErr := os.ReadFile(path); readErr == nil {
					if len(data) == 0 {
						log("container log is empty")
					} else {
						if len(data) > 4096 {
							data = data[len(data)-4096:]
						}
						log("container output:\n%s", strings.TrimSpace(string(data)))
					}
				} else {
					log("container log unreadable: %v", readErr)
				}
			} else {
				log("container log not found (no state record?)")
			}
		}
	}
	if _, ok := runtime.(*DockerRuntime); ok {
		if err := logRuntimeContainerDiagnostics(runtime, log, name); err != nil {
			return err
		}
	}
	return fmt.Errorf("container %s did not become ready on port %d within %s", name, port, timeout)
}

func (s *Server) waitForContainerReady(log func(string, ...any), name string, port int, timeout time.Duration) error {
	return s.waitForRuntimeContainerReady(s.runtime, log, name, port, timeout)
}

// waitForEdgeProxyReady probes the route nginx answers itself. "/" must not be
// used: in session mode it goes back through relayd, whose handler needs the
// lane lock the caller is holding, so the probe could never succeed. The app
// slot behind the proxy has already passed its own readiness check.
func (s *Server) waitForEdgeProxyReady(log func(string, ...any), name string) error {
	return s.waitForRuntimeContainerReadyOnPath(s.runtime, log, name, 3000, 15*time.Second, edgeProxyHealthPath)
}

func runtimeHTTPReady(address string) bool {
	return runtimeHTTPReadyOnPath(address, "")
}

func runtimeHTTPReadyOnPath(address, readinessPath string) bool {
	client := &http.Client{
		Timeout:       2 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			DisableKeepAlives: true,
		},
	}
	path := "/"
	if readinessPath != "" {
		path = readinessPath
	}
	req, err := http.NewRequest(http.MethodGet, "http://"+address+path, nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", "Relay-Readiness/1")
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	// Preserve legacy process-level readiness unless the Lane explicitly
	// configures an application path. An opt-in path must return HTTP 2xx.
	return readinessPath == "" || resp.StatusCode >= 200 && resp.StatusCode < 300
}

// edgeProxyHealthPath is answered by the edge proxy without any upstream.
const edgeProxyHealthPath = "/__relay/health"

func (s *Server) edgeProxyConfigPath(app string, env DeployEnv, branch string) string {
	dir := filepath.Join(s.dataDir, "edge-proxy")
	mustMkdir(dir)
	return filepath.Join(dir, fmt.Sprintf("%s__%s__%s.nginx.conf", safe(app), safe(string(env)), safe(branch)))
}

func edgeCookieName(app string, env DeployEnv, branch string) string {
	return fmt.Sprintf("relay_slot_%s_%s_%s", safe(app), safe(string(env)), safe(branch))
}

func (s *Server) renderEdgeProxyConfig(app string, env DeployEnv, branch string, activeSlot string, standbySlot string, servicePort int, mode string, trafficMode string, splitPercent int) (string, error) {
	activeUpstream := fmt.Sprintf("%s:%d", s.slotUpstreamHost(app, env, branch, activeSlot), s.slotPort(app, env, branch, activeSlot, servicePort))
	standbyMode := normalizeActiveSlot(standbySlot)
	trafficMode = firstNonEmpty(normalizeTrafficMode(trafficMode), "edge")
	variants := s.edgeVariantRoutingFor(app, env, branch, servicePort, trafficMode)
	splitPercent = normalizeTrafficSplitPercent(splitPercent)
	relayPort := listenAddrPort(s.httpAddr)
	policy := s.laneEdgePolicy(app, env, branch, mode)
	session := trafficMode == "session"
	// Session lanes use the same subrequest to learn whether relayd is there.
	askRelay := relayPort > 0 && (policy.needsRelay() || session)
	var conf strings.Builder
	conf.WriteString("# relay-access " + policy.signature() + "\n")
	conf.WriteString("worker_processes auto;\n")
	// Redirect pid to /tmp so /var/run does not need to be writable.
	conf.WriteString("pid /tmp/nginx.pid;\n")
	conf.WriteString("events { worker_connections 1024; }\n")
	conf.WriteString("http {\n")
	// Route all nginx temp/cache paths into /tmp so the container only needs
	// one writable tmpfs mount and /var/cache/nginx stays on the read-only fs.
	conf.WriteString("  client_body_temp_path /tmp/client_temp;\n")
	conf.WriteString("  proxy_temp_path       /tmp/proxy_temp;\n")
	conf.WriteString("  fastcgi_temp_path     /tmp/fastcgi_temp;\n")
	conf.WriteString("  uwsgi_temp_path       /tmp/uwsgi_temp;\n")
	conf.WriteString("  scgi_temp_path        /tmp/scgi_temp;\n")
	conf.WriteString("  include /etc/nginx/mime.types;\n")
	conf.WriteString("  default_type application/octet-stream;\n")
	// Variant maps use "cookie|variant" keys; the default bucket (one CPU
	// cache line) is too small for them and nginx refuses the config.
	conf.WriteString("  map_hash_bucket_size 128;\n")
	conf.WriteString("  map $http_upgrade $connection_upgrade {\n")
	conf.WriteString("    default upgrade;\n")
	conf.WriteString("    '' close;\n")
	conf.WriteString("  }\n")
	// This hop (Caddy -> this nginx -> app container) is always plain HTTP,
	// so $scheme below is always "http" regardless of what the public
	// client actually used. An incoming X-Forwarded-Proto (set correctly by
	// Caddy, or passed through from an upstream CDN like Cloudflare) must
	// win over that — otherwise every app behind Relay is told every
	// request is HTTP even when it wasn't, and any app that redirects
	// http->https based on that header redirects forever (client is on
	// https, gets told it's http, redirects to https, loops — this is
	// exactly what "Flexible" SSL mode on Cloudflare triggers).
	conf.WriteString("  map $http_x_forwarded_proto $relay_xfp {\n")
	conf.WriteString("    default $http_x_forwarded_proto;\n")
	conf.WriteString("    '' $scheme;\n")
	conf.WriteString("  }\n")
	conf.WriteString("  resolver 127.0.0.11 ipv6=off valid=5s;\n")
	conf.WriteString("  client_max_body_size 0;\n")
	conf.WriteString("  large_client_header_buffers 4 16k;\n")
	conf.WriteString("  error_log /dev/stderr;\n")
	// The real visitor IP: Cloudflare's header when it's in front, else the
	// first X-Forwarded-For hop (set by Caddy), else the TCP peer.
	conf.WriteString("  map $http_x_forwarded_for $relay_xff_first {\n")
	conf.WriteString("    default $remote_addr;\n")
	conf.WriteString("    \"~^ *(?<relay_xff_ip>[^, ]+)\" $relay_xff_ip;\n")
	conf.WriteString("  }\n")
	conf.WriteString("  map $http_cf_connecting_ip $relay_client_ip {\n")
	conf.WriteString("    default $http_cf_connecting_ip;\n")
	conf.WriteString("    \"\" $relay_xff_first;\n")
	conf.WriteString("  }\n")
	// The address access rules rely on. $relay_client_ip above is for logs: its
	// headers can be set by the visitor.
	conf.WriteString("  map $http_x_forwarded_for $relay_forwarded_ip {\n")
	conf.WriteString("    default $remote_addr;\n")
	conf.WriteString("    \"~(?<relay_last_hop>[^, ]+) *$\" $relay_last_hop;\n")
	conf.WriteString("  }\n")
	aclIP := "$remote_addr"
	if policy.TrustForwarded {
		aclIP = "$relay_forwarded_ip"
	}
	if policy.Access == AccessPolicyIPAllowlist {
		conf.WriteString("  geo " + aclIP + " $relay_ip_allowed {\n    default 0;\n" + nginxAllowlist(policy.Allowlist) + "  }\n")
	}
	if relayPort > 0 {
		conf.WriteString(fmt.Sprintf("  upstream relay_control {\n    server host.docker.internal:%d max_fails=0;\n    keepalive 8;\n  }\n", relayPort))
	}
	conf.WriteString(variants.HTTPBlock)
	conf.WriteString(edgeAccessLogFormat(app, env, branch))
	conf.WriteString("  access_log /dev/stdout relay_json;\n")
	conf.WriteString("  map $arg___relay_target $relay_slot_override {\n")
	conf.WriteString("    default \"\";\n")
	conf.WriteString(fmt.Sprintf("    ~*^(new|live|active|%s)$ %s;\n", activeSlot, activeSlot))
	if standbyMode != "" {
		conf.WriteString(fmt.Sprintf("    ~*^(old|previous|standby|draining|%s)$ %s;\n", standbyMode, standbyMode))
	}
	conf.WriteString("  }\n")
	if standbyMode != "" && splitPercent < 100 {
		conf.WriteString("  split_clients $request_id $relay_weighted_slot {\n")
		conf.WriteString(fmt.Sprintf("    %d%% %s;\n", splitPercent, activeSlot))
		conf.WriteString(fmt.Sprintf("    * %s;\n", standbyMode))
		conf.WriteString("  }\n")
	}
	if session {
		cookieName := edgeCookieName(app, env, branch)
		conf.WriteString(fmt.Sprintf("  map $cookie_%s $relay_slot_cookie {\n", cookieName))
		if standbyMode != "" && splitPercent < 100 {
			conf.WriteString("    default $relay_weighted_slot;\n")
		} else {
			conf.WriteString(fmt.Sprintf("    default %s;\n", activeSlot))
		}
		conf.WriteString(fmt.Sprintf("    \"~(^|\\.)%s$\" %s;\n", activeSlot, activeSlot))
		if standbyMode != "" {
			conf.WriteString(fmt.Sprintf("    \"~(^|\\.)%s$\" %s;\n", standbyMode, standbyMode))
		}
		conf.WriteString("  }\n")
		conf.WriteString("  map $relay_slot_override $relay_target_slot {\n")
		conf.WriteString("    default $relay_slot_cookie;\n")
		conf.WriteString(fmt.Sprintf("    ~^%s$ %s;\n", activeSlot, activeSlot))
		if standbyMode != "" {
			conf.WriteString(fmt.Sprintf("    ~^%s$ %s;\n", standbyMode, standbyMode))
		}
		conf.WriteString("  }\n")
	} else {
		conf.WriteString("  map $relay_slot_override $relay_target_slot {\n")
		if standbyMode != "" && splitPercent < 100 {
			conf.WriteString("    default $relay_weighted_slot;\n")
		} else {
			conf.WriteString(fmt.Sprintf("    default %s;\n", activeSlot))
		}
		conf.WriteString(fmt.Sprintf("    ~^%s$ %s;\n", activeSlot, activeSlot))
		if standbyMode != "" {
			conf.WriteString(fmt.Sprintf("    ~^%s$ %s;\n", standbyMode, standbyMode))
		}
		conf.WriteString("  }\n")
	}
	conf.WriteString(fmt.Sprintf("  map $relay_target_slot $relay_upstream {\n    default %s;\n", activeUpstream))
	conf.WriteString(fmt.Sprintf("    ~^%s$ %s;\n", activeSlot, activeUpstream))
	if standbyMode != "" {
		conf.WriteString(fmt.Sprintf("    ~^%s$ %s:%d;\n", standbyMode, s.slotUpstreamHost(app, env, branch, standbyMode), s.slotPort(app, env, branch, standbyMode, servicePort)))
	}
	conf.WriteString("  }\n")
	// Generate token once; used by both the presence.js location and session mode.
	var edgeToken string
	if relayPort > 0 {
		var tokenErr error
		edgeToken, tokenErr = s.edgeSessionToken(app, env, branch)
		if tokenErr != nil {
			return "", tokenErr
		}
	}
	if session && relayPort > 0 {
		// $relay_control is "up" when relayd answered this request's subrequest.
		conf.WriteString("  map $relay_control $relay_session_target {\n")
		conf.WriteString("    default http://$relay_upstream$request_uri;\n")
		conf.WriteString("    up http://relay_control/api/edge/session-proxy;\n  }\n")
		conf.WriteString("  map $relay_control $relay_edge_token {\n    default \"\";\n")
		conf.WriteString(fmt.Sprintf("    up \"%s\";\n  }\n", edgeToken))
	}
	conf.WriteString("  server {\n")
	conf.WriteString("    listen 3000;\n")
	conf.WriteString("    location = " + edgeProxyHealthPath + " {\n")
	conf.WriteString("      access_log off;\n")
	conf.WriteString("      add_header Content-Type text/plain;\n")
	conf.WriteString("      add_header " + edgeAccessHeader + " " + policy.signature() + ";\n")
	conf.WriteString("      return 200 'ok';\n")
	conf.WriteString("    }\n")
	if askRelay {
		conf.WriteString("    location = /__relay/authz {\n")
		conf.WriteString("      access_log off;\n")
		conf.WriteString("      internal;\n")
		conf.WriteString("      proxy_pass_request_body off;\n")
		conf.WriteString("      proxy_set_header Content-Length \"\";\n")
		conf.WriteString("      proxy_set_header Cookie $http_cookie;\n")
		conf.WriteString("      proxy_set_header Authorization $http_authorization;\n")
		conf.WriteString("      proxy_set_header X-Relay-Token $http_x_relay_token;\n")
		conf.WriteString("      proxy_http_version 1.1;\n")
		conf.WriteString("      proxy_set_header Connection \"\";\n")
		conf.WriteString(fmt.Sprintf("      proxy_set_header Host host.docker.internal:%d;\n", relayPort))
		conf.WriteString("      proxy_set_header X-Forwarded-For " + aclIP + ";\n")
		conf.WriteString("      proxy_set_header X-Real-IP " + aclIP + ";\n")
		conf.WriteString("      proxy_set_header X-Forwarded-Proto $relay_xfp;\n")
		conf.WriteString("      proxy_set_header X-Forwarded-Host $host;\n")
		conf.WriteString("      proxy_set_header X-Original-Uri $request_uri;\n")
		conf.WriteString("      proxy_connect_timeout 2s;\n")
		conf.WriteString("      proxy_read_timeout 5s;\n")
		if !policy.needsRelay() {
			// This proxy already enforces the policy. Without relayd the
			// request goes straight to the slot.
			conf.WriteString("      error_page 500 502 503 504 = @relay_down;\n")
		}
		conf.WriteString("      proxy_pass http://relay_control" + edgeAuthPath(app, env, branch) + ";\n")
		conf.WriteString("    }\n")
		conf.WriteString("    location @relay_down {\n      access_log off;\n      return 204;\n    }\n")
		conf.WriteString("    location @relay_auth_unavailable {\n")
		conf.WriteString("      add_header Content-Type text/plain always;\n")
		conf.WriteString("      add_header Retry-After 5 always;\n")
		conf.WriteString("      return 503 'access check unavailable';\n")
		conf.WriteString("    }\n")
		conf.WriteString("    location @relay_unauthorized {\n")
		conf.WriteString("      add_header Content-Type text/plain always;\n")
		conf.WriteString("      return 401 'relay login required';\n")
		conf.WriteString("    }\n")
	}
	if askRelay || policy.Access == AccessPolicyIPAllowlist {
		conf.WriteString("    location @relay_forbidden {\n")
		conf.WriteString("      add_header Content-Type text/plain always;\n")
		conf.WriteString("      return 403 'request blocked';\n")
		conf.WriteString("    }\n")
	}
	laneHeaders := func(token string) {
		conf.WriteString("      proxy_set_header X-Relay-Edge-Token " + token + ";\n")
		conf.WriteString(fmt.Sprintf("      proxy_set_header X-Relay-Lane-App \"%s\";\n", app))
		conf.WriteString(fmt.Sprintf("      proxy_set_header X-Relay-Lane-Env \"%s\";\n", env))
		conf.WriteString(fmt.Sprintf("      proxy_set_header X-Relay-Lane-Branch \"%s\";\n", branch))
	}
	if relayPort > 0 {
		// Browsers with cached HTML from a prior session deployment will request
		// /__relay/presence.js even after the app is switched to a non-session
		// traffic mode. Route it directly to relayd in all modes so it never
		// falls through to the app container (which always returns 404 for it).
		conf.WriteString("    location = /__relay/presence.js {\n")
		conf.WriteString("      access_log off;\n")
		conf.WriteString("      proxy_http_version 1.1;\n")
		conf.WriteString("      proxy_set_header Host $host;\n")
		conf.WriteString("      proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;\n")
		conf.WriteString("      proxy_set_header X-Forwarded-Proto $relay_xfp;\n")
		laneHeaders(strconv.Quote(edgeToken))
		conf.WriteString("      proxy_set_header X-Relay-Original-Uri /__relay/presence.js;\n")
		conf.WriteString("      error_page 502 504 = @relay_quiet;\n")
		conf.WriteString("      proxy_pass " + edgeSessionProxyURL(relayPort, "host.docker.internal", app, env, branch) + ";\n")
		conf.WriteString("    }\n")
		conf.WriteString("    location @relay_quiet {\n      access_log off;\n      add_header Cache-Control no-store;\n      return 204;\n    }\n")
		if session {
			// Heartbeats belong to relayd. The app must never see them.
			conf.WriteString("    location = " + edgePresencePath + " {\n")
			conf.WriteString("      access_log off;\n")
			conf.WriteString("      proxy_set_header Host $host;\n")
			conf.WriteString("      proxy_set_header X-Forwarded-Proto $relay_xfp;\n")
			laneHeaders(strconv.Quote(edgeToken))
			conf.WriteString("      proxy_set_header X-Relay-Original-Uri $request_uri;\n")
			conf.WriteString("      error_page 502 504 = @relay_quiet;\n")
			conf.WriteString("      proxy_pass http://relay_control/api/edge/session-proxy;\n")
			conf.WriteString("    }\n")
		}
		// Any page on any app can POST {vote|rating|comment} here; Relay files
		// it under the variant this visitor is actually being served.
		conf.WriteString("    location = /__relay/feedback {\n")
		conf.WriteString("      client_max_body_size 8k;\n")
		conf.WriteString("      proxy_http_version 1.1;\n")
		conf.WriteString("      proxy_set_header Host $host;\n")
		laneHeaders(strconv.Quote(edgeToken))
		conf.WriteString("      proxy_set_header X-Relay-Variant $relay_variant;\n")
		conf.WriteString("      proxy_set_header X-Relay-Client-IP $relay_client_ip;\n")
		conf.WriteString(fmt.Sprintf("      proxy_pass http://host.docker.internal:%d/api/edge/feedback;\n", relayPort))
		conf.WriteString("    }\n")
	}
	proxyHeaders := func() {
		conf.WriteString("      proxy_http_version 1.1;\n")
		conf.WriteString("      proxy_set_header Host $host;\n")
		conf.WriteString("      proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;\n")
		conf.WriteString("      proxy_set_header X-Forwarded-Proto $relay_xfp;\n")
		conf.WriteString("      proxy_set_header Upgrade $http_upgrade;\n")
		conf.WriteString("      proxy_set_header Connection $connection_upgrade;\n")
		conf.WriteString("      proxy_request_buffering off;\n")
		conf.WriteString("      proxy_buffering off;\n")
		conf.WriteString("      proxy_read_timeout 300s;\n")
		conf.WriteString("      proxy_send_timeout 300s;\n")
		conf.WriteString("      proxy_connect_timeout 5s;\n")
	}
	conf.WriteString("    location / {\n")
	if policy.Access == AccessPolicyIPAllowlist {
		conf.WriteString("      if ($relay_ip_allowed != 1) {\n        return 403;\n      }\n")
	}
	if askRelay {
		conf.WriteString("      auth_request /__relay/authz;\n")
		conf.WriteString("      auth_request_set $relay_control $upstream_http_x_relay_control;\n")
		if policy.Access == AccessPolicySignedLink {
			conf.WriteString("      auth_request_set $relay_auth_cookie $upstream_http_set_cookie;\n")
			conf.WriteString("      add_header Set-Cookie $relay_auth_cookie always;\n")
		}
		conf.WriteString("      error_page 401 = @relay_unauthorized;\n")
		conf.WriteString("      error_page 500 = @relay_auth_unavailable;\n")
	} else if policy.needsRelay() {
		// relayd has no TCP address to ask, so nothing can grant access.
		conf.WriteString("      return 503;\n")
	}
	if askRelay || policy.Access == AccessPolicyIPAllowlist {
		conf.WriteString("      error_page 403 = @relay_forbidden;\n")
	}
	proxyHeaders()
	if session && relayPort > 0 {
		laneHeaders("$relay_edge_token")
		conf.WriteString("      proxy_set_header X-Relay-Original-Uri $request_uri;\n")
		conf.WriteString("      proxy_set_header X-Forwarded-Host $host;\n")
		conf.WriteString("      error_page 502 = @relay_recover;\n")
		// The map holds the complete upstream URI for either destination.
		conf.WriteString("      proxy_pass $relay_session_target;\n")
	} else {
		conf.WriteString("      add_header X-Relay-Target $relay_target_slot always;\n")
		conf.WriteString(fmt.Sprintf("      add_header X-Relay-Traffic-Mode \"%s\" always;\n", trafficMode))
		conf.WriteString(variants.LocationHead)
		// Set (or clear, when empty) the variant header so a client can never
		// spoof which build it was served.
		conf.WriteString("      proxy_set_header X-Relay-Variant $relay_variant;\n")
		conf.WriteString("      proxy_set_header X-Real-IP $relay_client_ip;\n")
		// A replica pool resolves to several addresses; if one refuses or is
		// restarting, nginx retries the next instead of returning a 502.
		// Requests that already streamed a body upstream are never retried.
		conf.WriteString("      proxy_next_upstream error timeout http_502 http_503 http_504;\n")
		conf.WriteString("      proxy_next_upstream_tries 3;\n")
		conf.WriteString("      proxy_next_upstream_timeout 15s;\n")
		conf.WriteString("      proxy_pass http://" + variants.Upstream + ";\n")
	}
	conf.WriteString("    }\n")
	if session && relayPort > 0 {
		// relayd went away after it authorized this request. The app may have
		// seen it already, so only reads are repeated.
		conf.WriteString("    location @relay_recover {\n")
		conf.WriteString("      if ($request_method !~ ^(GET|HEAD)$) {\n        return 502;\n      }\n")
		conf.WriteString("      if ($relay_control != up) {\n        return 502;\n      }\n")
		proxyHeaders()
		conf.WriteString("      proxy_set_header X-Relay-Edge-Token \"\";\n")
		conf.WriteString("      proxy_pass http://$relay_upstream$request_uri;\n")
		conf.WriteString("    }\n")
	}
	conf.WriteString("  }\n")
	conf.WriteString("}\n")
	return conf.String(), nil
}

// edgeAccessLogFormat is the per-request JSON line the edge proxy writes to
// stdout. Relay tails it into analytics (edge_analytics.go) and the rollout
// assessor reads ts/status/slot, so those field names must stay stable.
func edgeAccessLogFormat(app string, env DeployEnv, branch string) string {
	return `  log_format relay_json escape=json '{"ts":$msec,"status":$status,"host":"$host",` +
		`"method":"$request_method","path":"$request_uri","slot":"$relay_target_slot",` +
		`"request_id":"$request_id","app":"` + app + `","env":"` + string(env) + `","branch":"` + branch + `",` +
		`"variant":"$relay_variant","ip":"$relay_client_ip","cc":"$http_cf_ipcountry",` +
		`"rt":"$request_time","bytes":"$body_bytes_sent","ua":"$http_user_agent",` +
		`"ref":"$http_referer","accept":"$http_accept"}';` + "\n"
}

func (s *Server) runSlotContainerWithRuntime(runtime ContainerRuntime, log func(string, ...any), app string, env DeployEnv, branch string, slot string, image string, servicePort int, networkName string, extraEnv map[string]string, laneVolumes ...string) error {
	containerName := appSlotContainerName(app, env, branch, slot)
	s.forgetEdgeSlotUpstreams(containerName)
	replicas := s.laneReplicas(app, env, branch)
	spec, err := s.buildAppContainerSpec(runtime, app, env, branch, containerName, image, servicePort, networkName, extraEnv)
	if err != nil {
		return err
	}
	s.removeSlotContainers(runtime, app, env, branch, slot)

	if _, station := runtime.(*StationRuntime); station {
		spec.Volumes = laneVolumes
	} else if len(laneVolumes) > 0 {
		// Lane State only learns these after the rollout succeeds.
		spec.Volumes = nil
		for _, v := range laneVolumes {
			if expanded := expandAppVolume(app, string(env), branch, v); expanded != "" {
				spec.Volumes = append(spec.Volumes, expanded)
			}
		}
	}
	// Record the pool before launching so a failure part-way still lets
	// removeSlotContainers find and clean up every replica it started.
	s.setSlotPoolSize(app, env, branch, slot, replicas)
	if err := s.setSlotPort(app, env, branch, slot, servicePort); err != nil {
		return fmt.Errorf("record slot port: %w", err)
	}
	alias := appSlotPoolAlias(app, env, branch, slot)
	t0 := time.Now()
	for i := 1; i <= replicas; i++ {
		replica := replicaContainerSpec(spec, appSlotReplicaName(app, env, branch, slot, i), alias)
		if log != nil {
			log("runtime run candidate: %s on %s (replica %d/%d)", replica.Name, networkName, i, replicas)
		}
		if err := runtime.RunDetached(replica); err != nil {
			s.removeSlotContainers(runtime, app, env, branch, slot)
			return err
		}
	}
	if log != nil {
		log("runtime run completed in %s", time.Since(t0).Round(time.Millisecond))
	}
	return nil
}

// buildAppContainerSpec is the spec every app container shares — slot
// replicas and production variants alike — so they get identical env,
// secrets, volumes, resource limits and sandboxing.
func (s *Server) buildAppContainerSpec(runtime ContainerRuntime, app string, env DeployEnv, branch string, containerName string, image string, servicePort int, networkName string, extraEnv map[string]string) (ContainerSpec, error) {
	secs, err := s.getAppSecrets(app, env, branch)
	if err != nil {
		return ContainerSpec{}, fmt.Errorf("load lane secrets: %w", err)
	}
	allEnv := make(map[string]string)
	for k, v := range extraEnv {
		allEnv[k] = v
	}
	for k, v := range secs {
		allEnv[k] = v
	}

	keys := make([]string, 0, len(allEnv))
	for k := range allEnv {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	envPairs := []string{fmt.Sprintf("PORT=%d", firstNonZero(servicePort, 3000))}
	for _, k := range keys {
		envPairs = append(envPairs, fmt.Sprintf("%s=%s", k, allEnv[k]))
	}

	spec := ContainerSpec{
		Name:             containerName,
		Image:            image,
		Network:          networkName,
		RestartPolicy:    "always",
		Env:              envPairs,
		ExtraHosts:       s.serviceHostAliasesForRuntime(runtime, app, env, branch),
		PortBindings:     []string{fmt.Sprintf("127.0.0.1::%d", firstNonZero(servicePort, 3000))},
		NoNewPrivileges:  true,
		DropCapabilities: []string{"ALL"},
		ReadOnlyRootFS:   s.appReadOnlyRootFS(),
		PIDsLimit:        256,
		User:             s.appRunAs(),
		Tmpfs:            []string{"/tmp:rw,noexec,nosuid,size=64m", "/run:rw,noexec,nosuid,size=8m", viteTempMount},
	}
	// A scratch image can place its executable at /app. Only add the
	// Vite-specific writable mount when /app is actually a directory.
	if _, station := runtime.(*StationRuntime); station {
		if info, err := os.Lstat(filepath.Join(stationSnapshotDir(image), "app")); err != nil || !info.IsDir() {
			spec.Tmpfs = spec.Tmpfs[:2]
		}
	}
	if st, err := s.getAppState(app, env, branch); err == nil && st != nil {
		if st.ResourceMode != "auto" {
			spec.CPULimit = st.CPULimit
			spec.MemLimit = st.MemLimit
		}
		for _, v := range st.Volumes {
			if expanded := expandAppVolume(app, string(env), branch, v); expanded != "" {
				spec.Volumes = append(spec.Volumes, expanded)
			}
		}
	}
	if spec.MemLimit == "" {
		// No explicit limit: cap the container to a host-sized default so one
		// leaky app can't OOM the whole host (relayd, builds, and the other
		// apps included). Docker's default memory-swap allowance (2x the cap)
		// lets the app spill to swap before the kernel kills anything. The
		// budget is split across however many apps are actually running so
		// it doesn't overcommit a small host the moment a third or fourth
		// app is deployed to it.
		if mb := defaultAppMemLimitMB(s.activeReplicaCount()); mb > 0 {
			spec.MemLimit = fmt.Sprintf("%dm", mb)
		}
	}
	return spec, nil
}

func (s *Server) runSlotContainer(log func(string, ...any), app string, env DeployEnv, branch string, slot string, image string, servicePort int, networkName string, extraEnv map[string]string, laneVolumes ...string) error {
	return s.runSlotContainerWithRuntime(s.runtime, log, app, env, branch, slot, image, servicePort, networkName, extraEnv, laneVolumes...)
}

func (s *Server) edgeProxyLock(app string, env DeployEnv, branch string) *sync.Mutex {
	key := app + "__" + string(env) + "__" + branch
	if lock, ok := s.edgeProxyLocks.Load(key); ok {
		return lock.(*sync.Mutex)
	}
	lock, _ := s.edgeProxyLocks.LoadOrStore(key, &sync.Mutex{})
	return lock.(*sync.Mutex)
}

func (s *Server) ensureEdgeProxy(log func(string, ...any), app string, env DeployEnv, branch string, networkName string, activeSlot string, standbySlot string, servicePort int, hostPort int, mode string, trafficMode string, publicHost string, splitPercent int, recreate bool) error {
	lock := s.edgeProxyLock(app, env, branch)
	lock.Lock()
	defer lock.Unlock()
	return s.ensureEdgeProxyLocked(log, app, env, branch, networkName, activeSlot, standbySlot, servicePort, hostPort, mode, trafficMode, publicHost, splitPercent, recreate)
}

// refreshLiveLaneTrafficPolicy updates a running edge proxy without replacing
// either app slot. That distinction matters for rolling releases: clients must
// receive their affinity cookie while the old slot is still the live target.
func (s *Server) refreshLiveLaneTrafficPolicyLocked(st, previous *AppState) error {
	if st == nil || st.Stopped || directMode(st.Mode) {
		return nil
	}
	runtime := s.runtimeForEngine(st.Engine)
	activeSlot := s.currentActiveSlotWithRuntime(runtime, st.App, st.Env, st.Branch, st)
	if activeSlot == "" {
		return nil
	}
	standbySlot := normalizeActiveSlot(st.StandbySlot)
	if standbySlot != "" && !runtime.IsRunning(appSlotContainerName(st.App, st.Env, st.Branch, standbySlot)) {
		standbySlot = ""
	}
	servicePort := firstNonZero(st.ServicePort, 3000)
	hostPort := firstNonZero(st.HostPort, defaultHostPort(st.Env))
	mode := firstNonEmpty(strings.ToLower(strings.TrimSpace(st.Mode)), "port")
	trafficMode := firstNonEmpty(normalizeTrafficMode(st.TrafficMode), "edge")
	if firstNonEmptyEngine(st.Engine) == EngineStation {
		return s.ensurestationEdgeProxy(nil, st.App, st.Env, st.Branch, activeSlot, standbySlot, servicePort, hostPort, mode, trafficMode, st.PublicHost, edgeProxyBindingChanged(previous, mode, hostPort, st.PublicHost))
	}
	recreate := edgeProxyBindingChanged(previous, mode, hostPort, st.PublicHost) ||
		edgeProxyPublishedPortChanged(runtime, st.App, st.Env, st.Branch, hostPort, mode, st.PublicHost)
	return s.ensureEdgeProxyLocked(nil, st.App, st.Env, st.Branch, appNetworkName(st.App, st.Env, st.Branch), activeSlot, standbySlot, servicePort, hostPort, mode, trafficMode, st.PublicHost, st.TrafficSplitPercent, recreate)
}

func (s *Server) edgeProxySpec(app string, env DeployEnv, branch, network string, hostPort int, mode, publicHost string) ContainerSpec {
	portBindings := []string{}
	normMode := strings.ToLower(strings.TrimSpace(mode))
	if normMode == "port" {
		portBindings = []string{fmt.Sprintf("%d:3000", hostPort)}
	} else if strings.TrimSpace(publicHost) != "" {
		portBindings = []string{fmt.Sprintf("127.0.0.1:%d:3000", hostPort)}
	}
	return ContainerSpec{
		Name:          appBaseContainerName(app, env, branch),
		Image:         getenv("RELAY_NGINX_IMAGE", "nginx:alpine"),
		Network:       network,
		RestartPolicy: "always",
		Volumes:       []string{fmt.Sprintf("%s:/etc/nginx/nginx.conf:ro", dockerPath(s.edgeProxyConfigPath(app, env, branch)))},
		PortBindings:  portBindings,
		ExtraHosts:    []string{"host.docker.internal:host-gateway"},
		// Run as the nginx user (uid=101) so the master process never needs
		// CAP_CHOWN or CAP_SETUID. nginx skips chowning temp dirs when it
		// detects it is already running as a non-root user, and workers fork
		// as the same uid without any setresuid() call.
		User:             "101:101",
		NoNewPrivileges:  true,
		DropCapabilities: []string{"ALL"},
		ReadOnlyRootFS:   true,
		PIDsLimit:        128,
		// /tmp is the only writable mount: pid file, all temp/cache paths,
		// and client body buffers go there via the generated nginx.conf.
		Tmpfs: []string{
			"/tmp:rw,noexec,nosuid,size=64m,mode=1777",
		},
	}
}

func (s *Server) ensureEdgeProxyLocked(log func(string, ...any), app string, env DeployEnv, branch string, networkName string, activeSlot string, standbySlot string, servicePort int, hostPort int, mode string, trafficMode string, publicHost string, splitPercent int, recreate bool) (err error) {
	activeSlot = normalizeActiveSlot(activeSlot)
	standbySlot = normalizeActiveSlot(standbySlot)
	if standbySlot != "" && !s.runtime.IsRunning(appSlotContainerName(app, env, branch, standbySlot)) {
		if log != nil {
			log("standby slot %s is no longer running; clearing stale old target", standbySlot)
		}
		standbySlot = ""
		if st, err := s.getAppState(app, env, branch); err == nil && st != nil {
			if normalizeActiveSlot(st.ActiveSlot) == activeSlot {
				st.StandbySlot = ""
				st.DrainUntil = 0
				_ = s.saveAppState(st)
				s.broadcastSnapshot()
			}
		}
	}
	containerName := appBaseContainerName(app, env, branch)
	wasRunning := s.runtime.IsRunning(containerName)
	previousPort := 0
	if wasRunning && recreate {
		previousPort = s.runtime.PublishedPort(containerName, 3000)
		if hostPort != previousPort && strings.ToLower(strings.TrimSpace(mode)) == "port" && !hostPortAvailable(hostPort) {
			return fmt.Errorf("host port %d is already in use; the lane keeps its current route", hostPort)
		}
	}
	// The mounted config must keep describing the live route when a change
	// fails, or the proxy's next restart would load a route to a removed slot.
	previousConfig, previousErr := os.ReadFile(s.edgeProxyConfigPath(app, env, branch))
	defer func() {
		if err != nil && previousErr == nil {
			_ = os.WriteFile(s.edgeProxyConfigPath(app, env, branch), previousConfig, 0644)
		}
	}()
	configPath := s.edgeProxyConfigPath(app, env, branch)
	configText, err := s.renderEdgeProxyConfig(app, env, branch, activeSlot, standbySlot, servicePort, mode, trafficMode, splitPercent)
	if err == nil {
		err = os.WriteFile(configPath, []byte(configText), 0644)
	}
	if err != nil {
		return fmt.Errorf("write edge proxy config: %w", err)
	}
	defer func() {
		if err != nil {
			return
		}
		s.saveLoadedEdgeConfig(app, env, branch, configText)
		if rules, _, _ := strings.Cut(configText, "\n"); previousErr == nil && !strings.HasPrefix(string(previousConfig), rules+"\n") {
			s.waitForEdgeAccess(containerName, strings.TrimPrefix(rules, "# relay-access "))
		}
	}()
	volumes := []string{
		fmt.Sprintf("%s:/etc/nginx/nginx.conf:ro", dockerPath(configPath)),
	}
	if err := validateEdgeProxyLogPaths(configPath, volumes); err != nil {
		return fmt.Errorf("edge proxy config validation failed: %w", err)
	}

	if recreate || !wasRunning {
		s.runtime.Remove(containerName)
		normMode := strings.ToLower(strings.TrimSpace(mode))
		spec := s.edgeProxySpec(app, env, branch, networkName, hostPort, mode, publicHost)
		if log != nil {
			log("runtime run edge: %s", containerName)
		}
		startErr := s.runtime.RunDetached(spec)
		if startErr != nil {
			startErr = fmt.Errorf("edge proxy start failed: %w", startErr)
		} else {
			startErr = s.waitForEdgeProxyReady(log, containerName)
		}
		if startErr != nil && wasRunning && previousErr == nil {
			// The previous proxy served traffic until it was replaced here.
			s.runtime.Remove(containerName)
			_ = os.WriteFile(configPath, previousConfig, 0644)
			spec.PortBindings = nil
			if previousPort > 0 {
				host := "127.0.0.1:"
				if normMode == "port" {
					host = ""
				}
				spec.PortBindings = []string{fmt.Sprintf("%s%d:3000", host, previousPort)}
			}
			if restoreErr := s.runtime.RunDetached(spec); restoreErr != nil {
				return fmt.Errorf("%w; restoring the previous edge proxy also failed: %v", startErr, restoreErr)
			}
		}
		return startErr
	}

	if log != nil {
		log("reloading edge proxy %s -> active=%s standby=%s traffic=%s split=%d%%", containerName, appSlotContainerName(app, env, branch, activeSlot), normalizeActiveSlot(standbySlot), firstNonEmpty(normalizeTrafficMode(trafficMode), "edge"), normalizeTrafficSplitPercent(splitPercent))
	}
	if out, testErr := s.runtime.Exec(containerName, []string{"nginx", "-t"}); testErr != nil {
		return fmt.Errorf("edge proxy config test failed: %v (%s)", testErr, strings.TrimSpace(string(out)))
	}
	out, reloadErr := s.runtime.Exec(containerName, []string{"nginx", "-s", "reload"})
	if reloadErr != nil {
		// PID file may be stale/empty while the master process is still bound to
		// the port (common after an OOM kill that zeroed the file). Recover by
		// finding the master PID, writing it back, and retrying the reload.
		if log != nil {
			log("edge proxy reload failed (%v); attempting PID recovery", reloadErr)
		}
		pidOut, pidErr := s.runtime.Exec(containerName, []string{
			"sh", "-c", `pid=$(ps -eo pid,comm | awk '$2=="nginx"{print $1;exit}'); [ -n "$pid" ] && printf '%s' "$pid" > /tmp/nginx.pid && echo "$pid"`,
		})
		if pidErr == nil && len(strings.TrimSpace(string(pidOut))) > 0 {
			if _, retryErr := s.runtime.Exec(containerName, []string{"nginx", "-s", "reload"}); retryErr == nil {
				return nil
			}
		}
		// nginx is not running at all; start it fresh.
		if _, startErr := s.runtime.Exec(containerName, []string{"nginx"}); startErr != nil {
			return fmt.Errorf("edge proxy reload failed: %v (%s)", reloadErr, strings.TrimSpace(string(out)))
		}
		return s.waitForEdgeProxyReady(log, containerName)
	}
	return nil
}

func edgeProxyLogDestinations(configText string) []string {
	paths := make([]string, 0, 4)
	scanner := bufio.NewScanner(strings.NewReader(configText))
	scanner.Buffer(make([]byte, 0, 4*1024), 128*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if idx := strings.Index(line, "#"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		directive := fields[0]
		if directive != "access_log" && directive != "error_log" {
			continue
		}
		dest := strings.TrimSuffix(strings.TrimSpace(fields[1]), ";")
		if dest == "" || dest == "off" {
			continue
		}
		paths = append(paths, filepath.ToSlash(dest))
	}
	return paths
}

func edgeProxyVolumeTarget(volume string) string {
	spec := strings.TrimSpace(volume)
	if spec == "" {
		return ""
	}
	idx := strings.LastIndex(spec, ":/")
	if idx < 0 {
		return ""
	}
	target := strings.TrimSpace(spec[idx+1:])
	if optIdx := strings.LastIndex(target, ":"); optIdx > 0 {
		opt := target[optIdx+1:]
		if !strings.Contains(opt, "/") && !strings.Contains(opt, "\\") {
			target = target[:optIdx]
		}
	}
	return filepath.ToSlash(strings.TrimSpace(target))
}

func validateEdgeProxyLogPaths(configPath string, volumes []string) error {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("read nginx config: %w", err)
	}
	dests := edgeProxyLogDestinations(string(data))
	if len(dests) == 0 {
		return nil
	}
	mountedTargets := make(map[string]struct{}, len(volumes))
	for _, vol := range volumes {
		if target := edgeProxyVolumeTarget(vol); target != "" {
			mountedTargets[target] = struct{}{}
		}
	}
	missing := make([]string, 0, len(dests))
	seen := map[string]struct{}{}
	for _, dest := range dests {
		if !strings.HasPrefix(dest, "/") || strings.HasPrefix(dest, "/dev/") {
			continue
		}
		if _, ok := mountedTargets[dest]; ok {
			continue
		}
		if _, dup := seen[dest]; dup {
			continue
		}
		seen[dest] = struct{}{}
		missing = append(missing, dest)
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("nginx config references file log path(s) without matching mounts: %s; use /dev/stdout and /dev/stderr or add matching bind mounts", strings.Join(missing, ", "))
	}
	return nil
}

// retireStandbySlot drops oldSlot from the edge proxy's routing map (via a
// graceful `nginx -s reload`, which stops new connections from being routed
// there without dropping ones already in flight) and only removes its
// container once that's confirmed applied. Removing the container first (the
// previous order) left a window where a sticky-session or in-flight request
// could resolve to a container that had already been torn down — a
// Cloudflare-visible 502 during every slot switch. A short pause after the
// reload gives nginx's already-established connections to the old upstream
// a moment to finish before the process under them disappears.
func (s *Server) retireStandbySlot(app string, env DeployEnv, branch string, activeSlot string, oldSlot string, servicePort int, hostPort int, mode string, trafficMode string, publicHost string) {
	lock := s.edgeProxyLock(app, env, branch)
	lock.Lock()
	defer lock.Unlock()
	s.retireStandbySlotLocked(app, env, branch, activeSlot, oldSlot, servicePort, hostPort, mode, trafficMode, publicHost)
}

func (s *Server) retireStandbySlotLocked(app string, env DeployEnv, branch string, activeSlot string, oldSlot string, servicePort int, hostPort int, mode string, trafficMode string, publicHost string) {

	// A cleanup timer belongs to one exact active/standby pair. If a newer
	// deployment changed that pair, this timer is stale and must do nothing.
	st, err := s.getAppState(app, env, branch)
	if err != nil || st == nil || normalizeActiveSlot(st.ActiveSlot) != normalizeActiveSlot(activeSlot) ||
		normalizeActiveSlot(st.StandbySlot) != normalizeActiveSlot(oldSlot) || st.Stopped {
		return
	}
	if err := s.ensureEdgeProxyLocked(nil, app, env, branch, appNetworkName(app, env, branch), activeSlot, "", servicePort, hostPort, mode, trafficMode, publicHost, 100, false); err != nil {
		return
	}
	// Session mode has already waited for every in-flight proxy request. An
	// extra sleep here holds the selection lock and stalls all new visitors.
	if trafficMode != "session" {
		time.Sleep(2 * time.Second)
	}
	s.removeSlotContainers(s.runtime, app, env, branch, oldSlot)
	if st, err := s.getAppState(app, env, branch); err == nil && st != nil {
		if normalizeActiveSlot(st.ActiveSlot) == normalizeActiveSlot(activeSlot) && normalizeActiveSlot(st.StandbySlot) == normalizeActiveSlot(oldSlot) {
			st.StandbySlot = ""
			st.DrainUntil = 0
			if st.TrafficMode == "session" {
				st.RolloutStatus = "drained"
			}
			_ = s.saveAppState(st)
			s.broadcastSnapshot()
		}
	}
}

func (s *Server) cleanupStandbySlotAfter(app string, env DeployEnv, branch string, activeSlot string, oldSlot string, servicePort int, hostPort int, mode string, trafficMode string, publicHost string, wait time.Duration) {
	// Never inline, even without a wait: swapContainer calls this holding the
	// lane lock that retireStandbySlot takes.
	go func() {
		time.Sleep(wait)
		for retry := 10 * time.Second; ; retry = min(2*retry, 5*time.Minute) {
			s.retireStandbySlot(app, env, branch, activeSlot, oldSlot, servicePort, hostPort, mode, trafficMode, publicHost)
			// Docker or the proxy may be down. The slot stays recorded as
			// standby until it is retired or the lane moves on.
			st, err := s.getAppState(app, env, branch)
			if err != nil || st == nil || st.Stopped || normalizeActiveSlot(st.ActiveSlot) != normalizeActiveSlot(activeSlot) ||
				normalizeActiveSlot(st.StandbySlot) != normalizeActiveSlot(oldSlot) {
				return
			}
			time.Sleep(retry)
		}
	}()
}

type edgeProxyAccessLogEntry struct {
	Ts     float64 `json:"ts"`
	Status int     `json:"status"`
	Slot   string  `json:"slot"`
}

func edgeProxyLogJSONPayload(line string) string {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "{") {
		return trimmed
	}
	parts := strings.SplitN(trimmed, " ", 2)
	if len(parts) < 2 {
		return ""
	}
	payload := strings.TrimSpace(parts[1])
	if strings.HasPrefix(payload, "{") {
		return payload
	}
	return ""
}

func (s *Server) assessRolloutLog(app string, env DeployEnv, branch string, activeSlot string, sinceMillis int64) (int, int, error) {
	containerName := appBaseContainerName(app, env, branch)
	if !s.runtime.IsRunning(containerName) {
		return 0, 0, fmt.Errorf("edge proxy %s is not running", containerName)
	}

	since := ""
	if sinceMillis > 0 {
		since = strconv.FormatInt(sinceMillis/1000, 10)
	}
	// 8s (was 3s): scanning up to 20000 log lines can legitimately take longer
	// than 3s under host load, and a cutoff scan used to be reported as a
	// clean, error-free result (see below) — silently undercounting requests
	// and letting a genuinely failing canary sail through the health check.
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	pr, err := s.runtime.LogStream(ctx, containerName, 20000, since)
	if err != nil {
		return 0, 0, err
	}
	if pr == nil {
		return 0, 0, fmt.Errorf("edge proxy log stream unavailable")
	}
	defer pr.Close()

	total := 0
	errorCount := 0
	scanner := bufio.NewScanner(pr)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		payload := edgeProxyLogJSONPayload(scanner.Text())
		if payload == "" {
			continue
		}
		var entry edgeProxyAccessLogEntry
		if err := json.Unmarshal([]byte(payload), &entry); err != nil {
			continue
		}
		tsMillis := int64(entry.Ts * 1000)
		if sinceMillis > 0 && tsMillis < sinceMillis {
			continue
		}
		if normalizeActiveSlot(entry.Slot) != normalizeActiveSlot(activeSlot) {
			continue
		}
		total++
		if entry.Status >= 500 {
			errorCount++
		}
	}
	if err := scanner.Err(); err != nil {
		// A deadline exceeded mid-scan means the read was cut off before it
		// reached the end of the window — total/errorCount are a partial,
		// potentially misleading sample, not a clean result. Treat that as a
		// failed assessment so the caller doesn't graduate a canary on
		// undercounted data. io.ErrClosedPipe / context.Canceled without a
		// deadline are the normal "reader closed after we were done" case
		// and are still safe to treat as success.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return total, errorCount, fmt.Errorf("log scan timed out before finishing: %w", err)
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, io.ErrClosedPipe) {
			return total, errorCount, nil
		}
		return total, errorCount, err
	}
	return total, errorCount, nil
}

func rolloutWatchKey(app string, env DeployEnv, branch string) string {
	return fmt.Sprintf("%s__%s__%s", app, env, branch)
}

func canaryAssessment(total, errors, minimum int, errorThreshold float64, logErr error) string {
	if logErr != nil || total < minimum {
		return "hold"
	}
	if total > 0 && float64(errors)*100/float64(total) > errorThreshold {
		return "rollback"
	}
	return "promote"
}

func (s *Server) startRolloutWatch(app string, env DeployEnv, branch string) {
	key := rolloutWatchKey(app, env, branch)
	s.rolloutWatchMu.Lock()
	if _, ok := s.rolloutWatches[key]; ok {
		s.rolloutWatchMu.Unlock()
		return
	}
	s.rolloutWatches[key] = struct{}{}
	s.rolloutWatchMu.Unlock()

	go func() {
		defer func() {
			s.rolloutWatchMu.Lock()
			delete(s.rolloutWatches, key)
			s.rolloutWatchMu.Unlock()
		}()

		st, err := s.getAppState(app, env, branch)
		if err != nil || st == nil {
			return
		}
		wait := time.Duration(normalizeRolloutAssessSeconds(st.RolloutAssessSeconds)) * time.Second
		time.Sleep(wait)

		for {
			st, err = s.getAppState(app, env, branch)
			if err != nil || st == nil {
				return
			}
			if normalizeActiveSlot(st.StandbySlot) == "" || strings.TrimSpace(st.RolloutStatus) != "monitoring" {
				return
			}

			total, errors, logErr := s.assessRolloutLog(app, env, branch, st.ActiveSlot, st.RolloutStartedAt)
			// A failed/inconclusive assessment (log stream unreachable, scan
			// timed out, container not running) must never be treated the same
			// as "no errors seen" — that would auto-promote a canary relay
			// never actually verified. Retry once after a short backoff before
			// giving up, since most causes here (a slow log read, a momentarily
			// busy proxy) are transient.
			if logErr != nil {
				time.Sleep(10 * time.Second)
				total, errors, logErr = s.assessRolloutLog(app, env, branch, st.ActiveSlot, st.RolloutStartedAt)
			}
			errorPercent := 0.0
			if total > 0 {
				errorPercent = (float64(errors) / float64(total)) * 100
			}
			minRequests := normalizeRolloutMinRequests(st.RolloutMinRequests)
			switch canaryAssessment(total, errors, minRequests, normalizeRolloutErrorPercent(st.RolloutErrorPercent), logErr) {
			case "rollback":
				_ = s.rollbackCanary(app, env, branch, fmt.Sprintf("%.2f%% 5xx over %d requests", errorPercent, total))
				return
			case "promote":
				_ = s.graduateCanary(app, env, branch, total, errorPercent, logErr)
				return
			default:
				s.auditLog("relay-rollout", "rollout.assess_pending", app, fmt.Sprintf("env=%s branch=%s requests=%d minimum=%d err=%v; holding current split", env, branch, total, minRequests, logErr))
				time.Sleep(wait)
			}
		}
	}()
}

func (s *Server) graduateCanary(app string, env DeployEnv, branch string, total int, errorPercent float64, assessErr error) error {
	lock := s.edgeProxyLock(app, env, branch)
	lock.Lock()
	defer lock.Unlock()
	st, err := s.getAppState(app, env, branch)
	if err != nil || st == nil {
		return err
	}
	if normalizeActiveSlot(st.StandbySlot) == "" || st.RolloutStatus != "monitoring" {
		return nil
	}
	st.TrafficSplitPercent = 100
	st.RolloutStartedAt = 0
	st.RolloutStatus = "graduated"
	st.DrainUntil = time.Now().Add(s.rolloutDrainDuration()).UnixMilli()
	if err := s.applyLaneRollout(st, func() error {
		return s.ensureEdgeProxyLocked(nil, app, env, branch, appNetworkName(app, env, branch), st.ActiveSlot, st.StandbySlot, st.ServicePort, st.HostPort, st.Mode, st.TrafficMode, st.PublicHost, 100, false)
	}); err != nil {
		return err
	}
	s.broadcastSnapshot()
	s.auditLog("relay-rollout", "rollout.graduate", app, fmt.Sprintf("env=%s branch=%s requests=%d error_percent=%.2f err=%v", env, branch, total, errorPercent, assessErr))
	if deployID := strings.TrimSpace(st.RolloutDeployID); deployID != "" {
		s.emitGitHubDeployStatusAsync(deployID)
	}
	// A zero drain duration must not try to reacquire this lane's lock inline.
	go s.cleanupStandbySlotAfter(app, env, branch, st.ActiveSlot, st.StandbySlot, st.ServicePort, st.HostPort, st.Mode, st.TrafficMode, st.PublicHost, s.rolloutDrainDuration())
	return nil
}

func (s *Server) rollbackCanary(app string, env DeployEnv, branch string, detail string) error {
	lock := s.edgeProxyLock(app, env, branch)
	lock.Lock()
	defer lock.Unlock()
	st, err := s.getAppState(app, env, branch)
	if err != nil || st == nil {
		return err
	}
	oldSlot := normalizeActiveSlot(st.StandbySlot)
	newSlot := normalizeActiveSlot(st.ActiveSlot)
	if oldSlot == "" || newSlot == "" {
		return nil
	}
	if err := s.ensureEdgeProxyLocked(nil, app, env, branch, appNetworkName(app, env, branch), oldSlot, "", st.ServicePort, st.HostPort, st.Mode, st.TrafficMode, st.PublicHost, 100, false); err != nil {
		return err
	}
	s.removeSlotContainers(s.runtime, app, env, branch, newSlot)
	st.ActiveSlot = oldSlot
	st.ServicePort = s.slotPort(app, env, branch, oldSlot, st.ServicePort)
	st.StandbySlot = ""
	st.DrainUntil = 0
	st.TrafficSplitPercent = 100
	st.RolloutStartedAt = 0
	st.RolloutStatus = "rolled_back"
	if st.PreviousImage != "" {
		st.CurrentImage = st.PreviousImage
		st.RepoHash = ""
	}
	_ = s.saveRolloutRollback(st)
	s.broadcastSnapshot()
	s.auditLog("relay-rollout", "rollout.rollback", app, fmt.Sprintf("env=%s branch=%s %s", env, branch, detail))
	go s.emitGitHubRolloutFailure(app, env, branch, detail)
	return nil
}

func (s *Server) resumeRolloutWatches() error {
	rows, err := s.db.Query(
		`SELECT app, env, branch
		 FROM app_state
		 WHERE COALESCE(standby_slot,'') != ''
		   AND COALESCE(rollout_status,'') = 'monitoring'`,
	)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var app string
		var env string
		var branch string
		if err := rows.Scan(&app, &env, &branch); err != nil {
			continue
		}
		s.startRolloutWatch(app, DeployEnv(env), branch)
	}
	return nil
}

// ensureGlobalProxy maintains a Caddy container that routes public_host domains
// to their respective per-app edge proxy ports, handling TLS automatically.
// It is called (in a goroutine) after any deploy or app config change.
// startACMEListener binds a lightweight HTTP server on RELAY_ACME_ADDR (default
// ":80") that:
//   - serves /.well-known/acme-challenge/* from the acme-webroot directory so
//     that external ACME clients (certbot, acme.sh) can complete HTTP-01
//     challenges without needing nginx or any other web server;
//   - redirects all other HTTP traffic to the same URL over HTTPS.
//
// If the address is already in use (e.g. Caddy is running with -p 80:80 via
// Docker), the bind silently fails and Caddy handles challenges itself.
// ─────────────────────────────────────────────────────────────────────────────
// Analytics: Caddy access-log tailer + IP geolocation + query handler
// ─────────────────────────────────────────────────────────────────────────────

// caddyLogEntry is the subset of Caddy's JSON access-log format we care about.
func (s *Server) startACMEListener() {
	s.acmeMu.Lock()
	defer s.acmeMu.Unlock()

	if s.acmeServer != nil {
		_ = s.acmeServer.Close()
		s.acmeServer = nil
	}
	if s.acmeListener != nil {
		_ = s.acmeListener.Close()
		s.acmeListener = nil
	}

	if s.acmeDisabled() {
		fmt.Println("ACME HTTP listener disabled")
		return
	}

	acmeAddr := getenv("RELAY_ACME_ADDR", ":80")
	ln, err := net.Listen("tcp", acmeAddr)
	if err != nil {
		// Port already claimed (e.g. by Caddy's Docker port binding) — that's
		// fine; Caddy will handle ACME challenges on its own.
		fmt.Fprintf(os.Stderr, "info: ACME HTTP listener could not bind %s (%v); challenges will be served by Caddy when Docker is available\n", acmeAddr, err)
		return
	}

	acmeMux := http.NewServeMux()
	// Serve challenge tokens from the local webroot directory.
	acmeMux.Handle("/.well-known/acme-challenge/",
		http.StripPrefix("/.well-known/acme-challenge/",
			http.FileServer(http.Dir(s.acmeWebroot))))
	// Redirect plain-HTTP traffic to HTTPS only when HTTPS is actually
	// configured.  Without this guard, local/dev installs with no domain
	// configured get stuck in an infinite redirect loop.
	// Enable by setting RELAY_HTTPS_REDIRECT=1 or by configuring a base
	// domain or dashboard host (which implies TLS is in use via Caddy).
	acmeMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		httpsRedirect := (getenv("RELAY_HTTPS_REDIRECT", "") != "" ||
			s.serverBaseDomain() != "" ||
			s.serverDashboardHost() != "") && !isHTTPSRequest(r)
		if httpsRedirect {
			target := "https://" + r.Host + r.URL.RequestURI()
			http.Redirect(w, r, target, http.StatusMovedPermanently)
			return
		}
		// No HTTPS configured: pass non-challenge traffic through without redirect.
		http.NotFound(w, r)
	})

	srv := &http.Server{
		Handler:           acmeMux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	s.acmeListener = ln
	s.acmeServer = srv
	fmt.Println("ACME HTTP listener on", acmeAddr)
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			fmt.Fprintf(os.Stderr, "ACME listener error: %v\n", err)
		}
		s.acmeMu.Lock()
		if s.acmeServer == srv {
			s.acmeServer = nil
		}
		if s.acmeListener == ln {
			s.acmeListener = nil
		}
		s.acmeMu.Unlock()
	}()
}

// caddyReverseProxy emits a reverse_proxy block that retries failed dials for
// a few seconds. Without it, the instant an upstream (an app's edge proxy, or
// relayd itself) restarts, every in-flight request becomes a 502 at Cloudflare.
func caddyReverseProxy(upstream string) string {
	return "\treverse_proxy " + upstream + " {\n" +
		"\t\tlb_try_duration 5s\n" +
		"\t\tlb_try_interval 250ms\n" +
		"\t}\n"
}

func customHostRuleBlock(rule customHostRule, relayPort int) (string, error) {
	switch rule.Action {
	case "redirect":
		target := rule.RedirectURL
		if rule.PreservePath {
			target += "{uri}"
		}
		return fmt.Sprintf("\tredir %s %d\n", target, rule.RedirectCode), nil
	case "reverse_proxy":
		return caddyReverseProxy(rule.UpstreamURL), nil
	case "static_response":
		var block strings.Builder
		if ct := strings.TrimSpace(rule.ResponseContentType); ct != "" {
			block.WriteString(fmt.Sprintf("\theader Content-Type %s\n", strconv.Quote(ct)))
		}
		block.WriteString(fmt.Sprintf("\trespond %s %d\n", strconv.Quote(rule.ResponseBody), rule.ResponseStatus))
		return block.String(), nil
	case "relay_dashboard":
		if relayPort <= 0 {
			return "", fmt.Errorf("relay dashboard host rules require Relay to listen on a TCP port")
		}
		return caddyReverseProxy(fmt.Sprintf("host.docker.internal:%d", relayPort)), nil
	default:
		return "", fmt.Errorf("unsupported custom host rule action: %s", rule.Action)
	}
}

// globalProxyAttachError reports app networks the global proxy could not join.
// The Caddyfile was still written and loaded, so the saved routes are live.
type globalProxyAttachError struct{ err error }

func (e *globalProxyAttachError) Error() string { return e.err.Error() }
func (e *globalProxyAttachError) Unwrap() error { return e.err }

// globalProxyConfigApplied reports whether err only describes lanes the proxy
// could not attach to, as opposed to a configuration the proxy did not load.
func globalProxyConfigApplied(err error) bool {
	_, ok := err.(*globalProxyAttachError)
	return ok
}

func (s *Server) ensureGlobalProxy() error {
	s.globalProxyMu.Lock()
	defer s.globalProxyMu.Unlock()
	if _, err := s.repairLegacyAppHostPortsFromRuntime(); err != nil {
		return err
	}

	rows, err := s.db.Query(`SELECT app, env, branch, COALESCE(engine,'docker'), public_host, COALESCE(public_hosts,''), COALESCE(host_port, 0) FROM app_state WHERE (public_host != '' OR COALESCE(public_hosts,'') != '') AND COALESCE(stopped,0)=0`)
	if err != nil {
		return err
	}
	defer rows.Close()

	type route struct {
		host  string
		block string
	}
	routeIndex := map[string]int{}
	var routes []route
	dockerNetworks := map[string]struct{}{}
	setRoute := func(host string, block string) {
		host = strings.TrimSpace(host)
		if host == "" || strings.TrimSpace(block) == "" {
			return
		}
		if idx, ok := routeIndex[host]; ok {
			routes[idx].block = block
			return
		}
		routeIndex[host] = len(routes)
		routes = append(routes, route{host: host, block: block})
	}
	for rows.Next() {
		var app string
		var env DeployEnv
		var branch string
		var engine string
		var publicHost string
		var publicHostsRaw string
		var hostPort int
		if err := rows.Scan(&app, &env, &branch, &engine, &publicHost, &publicHostsRaw, &hostPort); err != nil {
			continue
		}
		primary, hosts := canonicalizePublicHosts(publicHost, parsePublicHosts(publicHostsRaw))
		if primary == "" {
			continue
		}
		upstream := ""
		if firstNonEmptyEngine(engine) == EngineDocker {
			upstream = fmt.Sprintf("%s:3000", appBaseContainerName(app, env, branch))
			dockerNetworks[appNetworkName(app, env, branch)] = struct{}{}
		} else if hostPort > 0 {
			upstream = fmt.Sprintf("host.docker.internal:%d", hostPort)
		}
		if upstream == "" {
			continue
		}
		for _, host := range hosts {
			setRoute(host, caddyReverseProxy(upstream))
		}
	}
	if dashboardHost := strings.TrimSpace(s.serverDashboardHost()); dashboardHost != "" {
		if relayPort := listenAddrPort(s.httpAddr); relayPort > 0 {
			setRoute(dashboardHost, caddyReverseProxy(fmt.Sprintf("host.docker.internal:%d", relayPort)))
		}
	}
	relayPort := listenAddrPort(s.httpAddr)
	for _, rule := range s.serverCustomHostRules() {
		block, err := customHostRuleBlock(rule, relayPort)
		if err != nil {
			return err
		}
		setRoute(rule.Host, block)
	}

	containerName := globalProxyName
	configDir := filepath.Join(s.dataDir, "global-proxy")
	markerPath := filepath.Join(configDir, "container.marker")
	if len(routes) == 0 {
		// Another Relay on this Docker host may own the container. Only an
		// installation that started it removes it.
		if _, err := os.Stat(markerPath); err == nil {
			s.runtime.Remove(containerName)
			_ = os.Remove(markerPath)
		}
		return nil
	}

	if err := os.MkdirAll(configDir, 0755); err != nil {
		return err
	}
	dataPath := filepath.Join(configDir, "data")
	if err := os.MkdirAll(dataPath, 0755); err != nil {
		return err
	}
	configPath := filepath.Join(configDir, "Caddyfile")

	var cf strings.Builder
	// Always emit a global options block so we can configure access logging
	// (and optionally the ACME email for Let's Encrypt account registration).
	cf.WriteString("{\n")
	if email := s.acmeEmailSetting(); email != "" {
		cf.WriteString(fmt.Sprintf("\temail %s\n", email))
	}
	cf.WriteString("\tlog {\n")
	cf.WriteString("\t\toutput file /logs/access.log {\n")
	cf.WriteString("\t\t\troll_size 50mb\n")
	cf.WriteString("\t\t\troll_keep 3\n")
	cf.WriteString("\t\t}\n")
	cf.WriteString("\t\tformat json\n")
	cf.WriteString("\t}\n")
	cf.WriteString("}\n\n")
	// DNS-01 challenge support: hosts fronted by a tunnel/CDN (Cloudflare
	// Tunnel, etc.) never let Let's Encrypt reach the origin directly, so
	// HTTP-01 and TLS-ALPN-01 both fail. DNS-01 proves ownership via a TXT
	// record instead and works regardless of what's in front of the origin.
	// Requires a Caddy image built with the cloudflare-dns plugin, set via
	// RELAY_CADDY_IMAGE (see docker/caddy/Dockerfile).
	cfToken := s.cloudflareAPITokenSetting()
	for _, r := range routes {
		cf.WriteString(strings.TrimSpace(r.host) + " {\n")
		if cfToken != "" {
			cf.WriteString("\ttls {\n\t\tdns cloudflare {env.CLOUDFLARE_API_TOKEN}\n\t}\n")
		}
		cf.WriteString(r.block)
		cf.WriteString("}\n\n")
	}
	if err := os.WriteFile(configPath, []byte(cf.String()), 0644); err != nil {
		return err
	}
	connectDockerNetworks := func() error {
		networks := make([]string, 0, len(dockerNetworks))
		for network := range dockerNetworks {
			networks = append(networks, network)
		}
		sort.Strings(networks)
		var connectErrs []error
		for _, network := range networks {
			if err := s.runtime.NetworkConnect(containerName, network); err != nil {
				connectErrs = append(connectErrs, fmt.Errorf("connect global proxy to %s: %w", network, err))
			}
		}
		if len(connectErrs) == 0 {
			return nil
		}
		return &globalProxyAttachError{err: errors.Join(connectErrs...)}
	}

	image := getenv("RELAY_CADDY_IMAGE", "caddy:alpine")
	// The image and Cloudflare token are only applied at container creation
	// (Docker has no live "docker update --env" for a running container), so
	// track what the container was last created with and force a recreate
	// when either changes — otherwise flipping on CLOUDFLARE_API_TOKEN would
	// silently do nothing until someone manually removes the container.
	desiredMarker := fmt.Sprintf("image=%s cf=%t", image, cfToken != "")
	if s.runtime.IsRunning(containerName) {
		if prev, _ := os.ReadFile(markerPath); string(prev) != desiredMarker {
			s.runtime.Remove(containerName)
		}
	}
	if err := os.WriteFile(markerPath, []byte(desiredMarker), 0644); err != nil {
		return err
	}

	if !s.runtime.IsRunning(containerName) {
		s.runtime.Remove(containerName)
		// Ensure the image is available before attempting to run
		_ = s.runtime.Pull(image)
		spec := ContainerSpec{
			Name:          containerName,
			Image:         image,
			RestartPolicy: "always",
			Volumes: []string{
				fmt.Sprintf("%s:/etc/caddy/Caddyfile:ro", dockerPath(configPath)),
				fmt.Sprintf("%s:/data", dockerPath(dataPath)),
				fmt.Sprintf("%s:/logs", dockerPath(s.caddyLogsDir)),
			},
			PortBindings:    []string{"80:80", "443:443", "443:443/udp"},
			ExtraHosts:      []string{"host.docker.internal:host-gateway"},
			NoNewPrivileges: true,
			PIDsLimit:       256,
		}
		if cfToken != "" {
			spec.Env = append(spec.Env, "CLOUDFLARE_API_TOKEN="+cfToken)
		}
		if err := s.runtime.RunDetached(spec); err != nil {
			return fmt.Errorf("global proxy start: %w", err)
		}
		return connectDockerNetworks()
	}

	connectErr := connectDockerNetworks()
	out, reloadErr := s.runtime.Exec(containerName, []string{"caddy", "reload", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile"})
	if reloadErr != nil {
		return errors.Join(connectErr, fmt.Errorf("global proxy reload: %v (%s)", reloadErr, strings.TrimSpace(string(out))))
	}
	return connectErr
}

// repairLegacyAppHostPortsFromRuntime backfills missing persisted host ports for
// upgraded installs by reading the live edge-proxy container port binding.
func (s *Server) repairLegacyAppHostPortsFromRuntime() (int, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}

	type candidate struct {
		app    string
		env    DeployEnv
		branch string
		engine string
	}

	rows, err := s.db.Query(`
		SELECT app, env, branch, COALESCE(engine,'')
		FROM app_state
		WHERE COALESCE(stopped,0)=0 AND COALESCE(host_port,0)=0`)
	if err != nil {
		return 0, err
	}

	var candidates []candidate
	for rows.Next() {
		var app string
		var envS string
		var branch string
		var engine string
		if err := rows.Scan(&app, &envS, &branch, &engine); err != nil {
			continue
		}

		candidates = append(candidates, candidate{
			app:    app,
			env:    normalizeDeployEnv(envS),
			branch: branch,
			engine: engine,
		})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}

	repaired := 0
	defer s.edgeRoutesChanged()
	for _, candidate := range candidates {
		runtime := s.runtimeForEngine(candidate.engine)
		if runtime == nil {
			continue
		}

		containerName := appBaseContainerName(candidate.app, candidate.env, candidate.branch)
		if !runtime.IsRunning(containerName) {
			continue
		}
		published := runtime.PublishedPort(containerName, 3000)
		if published <= 0 {
			continue
		}

		if _, err := s.db.Exec(
			`UPDATE app_state
			 SET host_port=?, updated_at=?
			 WHERE app=? AND env=? AND branch=? AND COALESCE(host_port,0)=0`,
			published, time.Now().UnixMilli(), candidate.app, string(candidate.env), candidate.branch,
		); err != nil {
			return repaired, err
		}
		repaired++
	}
	return repaired, nil
}

func (s *Server) currentActiveSlotWithRuntime(runtime ContainerRuntime, app string, env DeployEnv, branch string, state *AppState) string {
	stored := ""
	if state != nil {
		stored = normalizeActiveSlot(state.ActiveSlot)
		if stored != "" && runtime.IsRunning(appSlotContainerName(app, env, branch, stored)) {
			return stored
		}
	}
	for _, slot := range []string{"blue", "green"} {
		if runtime.IsRunning(appSlotContainerName(app, env, branch, slot)) {
			return slot
		}
	}
	return stored
}

func (s *Server) currentActiveSlot(app string, env DeployEnv, branch string, state *AppState) string {
	return s.currentActiveSlotWithRuntime(s.runtime, app, env, branch, state)
}

func (s *Server) swapContainer(log func(string, ...any), req DeployRequest, imageTag string, networkName string, extraEnv map[string]string) error {
	servicePort := firstNonZero(req.ServicePort, 3000)
	hostPort := firstNonZero(req.HostPort, defaultHostPort(req.Env))
	mode := firstNonEmpty(strings.ToLower(strings.TrimSpace(req.Mode)), "port")
	trafficMode := firstNonEmpty(normalizeTrafficMode(req.TrafficMode), "edge")
	if networkName == "" {
		networkName = appNetworkName(req.App, req.Env, req.Branch)
	}
	if req.ReadinessPath == "" && !directMode(mode) {
		req.ReadinessPath = s.imageReadinessPath(req.App, req.Env, req.Branch, imageTag)
	}
	if err := s.runtime.EnsureNetwork(networkName); err != nil {
		return fmt.Errorf("ensure app network: %w", err)
	}

	if directMode(mode) {
		return s.swapDirect(log, req, imageTag, networkName, extraEnv)
	}

	// Resolve port conflict for restart/runContainer paths that bypass runDeploy.
	// (runDeploy calls resolvePortConflict earlier; the second call is a no-op when the port is free.)
	if !req.HostPortExplicit {
		conflictReq := req
		conflictReq.HostPort = hostPort
		s.resolvePortConflict(s.runtime, &conflictReq, log)
		hostPort = conflictReq.HostPort
	}

	state, _ := s.getAppState(req.App, req.Env, req.Branch)
	activeSlot := s.currentActiveSlot(req.App, req.Env, req.Branch, state)
	nextSlot := nextActiveSlot(activeSlot)
	candidateName := appSlotContainerName(req.App, req.Env, req.Branch, nextSlot)
	// A completed or interrupted earlier rollout can leave this slot recorded
	// as standby even after its container stopped. Its delayed drain timer will
	// otherwise still believe it owns nextSlot and can remove the new rollback
	// candidate moments after it starts. Retire and clear that old standby
	// ownership before reusing the slot.
	if state != nil && normalizeActiveSlot(state.StandbySlot) == nextSlot {
		if state.TrafficMode == "session" && s.runtime.IsRunning(candidateName) {
			if !req.ForceDrain {
				return fmt.Errorf("previous version still serves live sessions; wait for its drain to finish before deploying again")
			}
			if log != nil {
				log("force-drain: terminating active sessions on slot %s to proceed with deploy", nextSlot)
			}
		} else if log != nil {
			log("clearing stale standby slot %s before candidate reuse", nextSlot)
		}
		s.retireStandbySlot(req.App, req.Env, req.Branch, activeSlot, nextSlot, servicePort, hostPort, mode, trafficMode, req.PublicHost)
		state, _ = s.getAppState(req.App, req.Env, req.Branch)
	}

	// nextSlot is the OTHER of only two slot names (blue/green), reused by
	// every deploy. If it's still running, it can only be a previous
	// deploy's standby that's mid-drain (this deploy started before that
	// one's rolloutDrainDuration elapsed) — runSlotContainer would
	// otherwise force-remove it unconditionally to make room, abruptly
	// cutting off any sticky-session user still pinned there with zero
	// grace. Finish its drain safely first: drop it from the edge proxy's
	// routing map (so nothing new can be sent to it) before removing it,
	// instead of yanking it out from under active traffic.
	if s.runtime.IsRunning(candidateName) {
		if state != nil && state.TrafficMode == "session" && normalizeActiveSlot(state.StandbySlot) == nextSlot {
			if !req.ForceDrain {
				return fmt.Errorf("previous version still serves live sessions; wait for its drain to finish before deploying again")
			}
			if log != nil {
				log("force-drain: terminating active sessions on slot %s to proceed with deploy", nextSlot)
			}
		} else if log != nil {
			log("slot %s still draining a previous deploy; finishing that drain before reuse", nextSlot)
		}
		s.retireStandbySlot(req.App, req.Env, req.Branch, activeSlot, nextSlot, servicePort, hostPort, mode, trafficMode, req.PublicHost)
	}

	if err := s.runSlotContainer(log, req.App, req.Env, req.Branch, nextSlot, imageTag, servicePort, networkName, extraEnv, req.stationVolumes...); err != nil {
		return err
	}
	if err := s.waitForSlotReplicasReady(s.runtime, log, req.App, req.Env, req.Branch, nextSlot, servicePort, s.rolloutReadyTimeoutDuration(), req.ReadinessPath); err != nil {
		s.removeSlotContainers(s.runtime, req.App, req.Env, req.Branch, nextSlot)
		return err
	}
	s.saveImagePort(imageTag, servicePort)

	// Keep the route reload and its matching state transition atomic with
	// respect to delayed drain cleanup from earlier deployments.
	proxyLock := s.edgeProxyLock(req.App, req.Env, req.Branch)
	proxyLock.Lock()
	defer proxyLock.Unlock()
	// The candidate can take minutes to become ready. Lane settings saved in
	// that time (hosts, limits, access policy) must not be overwritten by the
	// copy read before the wait, so plan the transition from the current row.
	if fresh, err := s.getAppState(req.App, req.Env, req.Branch); err == nil && fresh != nil {
		state = fresh
	}

	// A slot whose container is gone (the lane was stopped) cannot drain.
	// Recording it would pin returning session visitors to a dead upstream.
	drainSlot := activeSlot
	if drainSlot != "" && !s.runtime.IsRunning(appSlotContainerName(req.App, req.Env, req.Branch, drainSlot)) {
		drainSlot = ""
	}
	recreateEdge := !s.runtime.IsRunning(appBaseContainerName(req.App, req.Env, req.Branch)) || activeSlot == ""
	recreateEdge = recreateEdge || edgeProxyBindingChanged(state, mode, hostPort, req.PublicHost)
	if !recreateEdge && edgeProxyPublishedPortChanged(s.runtime, req.App, req.Env, req.Branch, hostPort, mode, req.PublicHost) {
		recreateEdge = true
	}
	splitPercent := defaultTrafficSplitPercent()
	if state != nil && normalizeActiveSlot(activeSlot) != "" {
		splitPercent = state.TrafficSplitPercent
	}
	if trafficMode == "session" {
		splitPercent = 100
	}
	canary := trafficMode != "session" && splitPercent > 0 && splitPercent < 100
	drainUntil := time.Now().Add(s.rolloutDrainDuration()).UnixMilli()
	if trafficMode == "session" {
		drainUntil = time.Now().Add(edgeMaxDrain()).UnixMilli()
	} else if canary {
		drainUntil = 0
	}
	var planned *AppState
	if state != nil {
		copyState := *state
		planned = &copyState
		planned.ActiveSlot, planned.TrafficMode = nextSlot, trafficMode
		planned.TrafficSplitPercent, planned.HostPort, planned.ServicePort = splitPercent, hostPort, servicePort
		if drainSlot != "" && drainSlot != nextSlot {
			planned.StandbySlot, planned.DrainUntil = drainSlot, drainUntil
			if trafficMode == "session" {
				planned.RolloutStartedAt, planned.RolloutDeployID, planned.RolloutStatus = time.Now().UnixMilli(), "", "draining"
			} else if canary {
				planned.RolloutStartedAt, planned.RolloutDeployID, planned.RolloutStatus = time.Now().UnixMilli(), "", "monitoring"
			} else {
				planned.RolloutStartedAt, planned.RolloutDeployID, planned.RolloutStatus = 0, "", "graduated"
			}
		} else {
			planned.StandbySlot, planned.DrainUntil, planned.RolloutStartedAt, planned.RolloutDeployID, planned.RolloutStatus = "", 0, 0, "", ""
		}
	}
	switchRoute := func() error {
		return s.ensureEdgeProxyLocked(log, req.App, req.Env, req.Branch, networkName, nextSlot, drainSlot, servicePort, hostPort, mode, trafficMode, req.PublicHost, splitPercent, recreateEdge)
	}
	var routeErr error
	if planned != nil {
		routeErr = s.applyLaneRollout(planned, switchRoute)
	} else {
		routeErr = switchRoute()
	}
	if routeErr != nil {
		if log != nil {
			log("edge proxy or Lane State transition failed: %v", routeErr)
		}
		// applyLaneRollout deliberately retains a route-live candidate when a
		// durable state write needs reconciliation.
		if !strings.Contains(routeErr.Error(), "pending reconciliation") {
			s.removeSlotContainers(s.runtime, req.App, req.Env, req.Branch, nextSlot)
		}
		return routeErr
	}
	state = planned

	if drainSlot != "" && drainSlot != nextSlot {
		oldName := appSlotContainerName(req.App, req.Env, req.Branch, activeSlot)
		if log != nil {
			if trafficMode == "session" {
				log("new visitors use %s; keeping existing sessions on %s until presence and requests drain", nextSlot, activeSlot)
			} else if canary {
				log("routing %d%% of traffic to new slot %s while keeping %s hot", splitPercent, nextSlot, activeSlot)
			} else {
				log("draining previous slot %s for %s", oldName, s.rolloutDrainDuration())
			}
		}
		s.broadcastSnapshot()
		if trafficMode == "session" {
			s.startSessionDrain(req.App, req.Env, req.Branch, nextSlot, activeSlot)
		} else if canary {
			s.startRolloutWatch(req.App, req.Env, req.Branch)
		} else {
			s.cleanupStandbySlotAfter(req.App, req.Env, req.Branch, nextSlot, activeSlot, servicePort, hostPort, mode, trafficMode, req.PublicHost, s.rolloutDrainDuration())
		}
	} else if state != nil {
		s.broadcastSnapshot()
	}
	return nil
}

func (s *Server) runContainer(log func(string, ...any), app string, env DeployEnv, branch string, image string, servicePort int, hostPort int, hostPortExplicit bool, mode string, trafficMode string, publicHost string, networkName string, extraEnv map[string]string) error {
	return s.swapContainer(log, DeployRequest{
		App:              app,
		Branch:           branch,
		Env:              env,
		ServicePort:      servicePort,
		HostPort:         hostPort,
		HostPortExplicit: hostPortExplicit,
		Mode:             mode,
		TrafficMode:      trafficMode,
		PublicHost:       publicHost,
	}, image, networkName, extraEnv)
}

func runCmdLoggedCtx(ctx context.Context, dir string, logw io.Writer, name string, args ...string) error {
	return runCmdLoggedEnvCtx(ctx, dir, logw, nil, name, args...)
}

func runCmdLoggedEnvCtx(ctx context.Context, dir string, logw io.Writer, extraEnv []string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), extraEnv...)
	cmd.Stdin = strings.NewReader("") // prevent Go from opening /dev/null for stdin
	cmd.Stdout = logw
	cmd.Stderr = logw
	return cmd.Run()
}

func deployLogLooksLikeOOMKill(logPath string, errMsg string) bool {
	combined := strings.ToLower(errMsg)
	if logPath != "" {
		if tail, err := readFileTail(logPath, 256*1024); err == nil {
			combined += "\n" + strings.ToLower(tail)
		}
	}
	return strings.Contains(combined, "exit code: 137") ||
		strings.Contains(combined, "exit status 137") ||
		strings.Contains(combined, "\nkilled\n") ||
		strings.Contains(combined, " killed\n") ||
		strings.Contains(combined, "\nkilled")
}

func readFileTail(path string, maxBytes int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	offset := int64(0)
	if st.Size() > maxBytes {
		offset = st.Size() - maxBytes
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return "", err
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// ---------------------- Auth + CORS ----------------------

func (s *Server) validateToken(token string) bool {
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(s.apiToken)) == 1
}

func (s *Server) requestToken(r *http.Request) (string, string) {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(strings.ToLower(h), "bearer ") {
		return strings.TrimSpace(h[7:]), "bearer"
	}
	if token := strings.TrimSpace(r.Header.Get("X-Relay-Token")); token != "" {
		return token, "header"
	}
	if c, err := r.Cookie(dashboardSessionCookie); err == nil && strings.TrimSpace(c.Value) != "" {
		return strings.TrimSpace(c.Value), "cookie"
	}
	// No query-string token fallback: durable credentials must never appear
	// in a URL (browser history, proxy/access logs, Referer headers). Every
	// current caller (dashboard fetch(), CLI transport) sends the token via
	// header or cookie instead.
	return "", ""
}

func isHTTPSRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func (s *Server) setDashboardSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	cookie := &http.Cookie{
		Name:     dashboardSessionCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPSRequest(r),
		MaxAge:   60 * 60 * 12,
	}
	cookie.Domain = s.sessionCookieDomainForRequest(r)
	http.SetCookie(w, cookie)
}

func (s *Server) clearDashboardSessionCookie(w http.ResponseWriter, r *http.Request) {
	cookie := &http.Cookie{
		Name:     dashboardSessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPSRequest(r),
		MaxAge:   -1,
	}
	cookie.Domain = s.sessionCookieDomainForRequest(r)
	http.SetCookie(w, cookie)
}

func isSameOriginRequest(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := r.Host
	if fh := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); fh != "" {
		host = fh
	}
	return strings.EqualFold(u.Host, host)
}

func normalizedRequestHost(r *http.Request) string {
	host := strings.TrimSpace(r.Host)
	if fh := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); fh != "" {
		host = fh
	}
	host = strings.TrimSpace(strings.Split(host, ",")[0])
	if parsedHost, _, err := net.SplitHostPort(host); err == nil {
		host = parsedHost
	}
	host = strings.TrimSuffix(strings.TrimSpace(host), ".")
	return strings.ToLower(host)
}

func requiresSameOrigin(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func parseAllowedOrigins(raw string) (map[string]struct{}, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return map[string]struct{}{}, false
	}
	origins := map[string]struct{}{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if part == "*" {
			return map[string]struct{}{}, true
		}
		u, err := url.Parse(part)
		if err != nil || u.Scheme == "" || u.Host == "" {
			continue
		}
		origins[strings.ToLower(u.Scheme+"://"+u.Host)] = struct{}{}
	}
	return origins, false
}

func getenvBool(k string, def bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(k)))
	if v == "" {
		return def
	}
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}

func (s *Server) isOriginAllowed(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	s.corsMu.RLock()
	allowAll := s.allowAllCORS
	origins := s.corsOrigins
	s.corsMu.RUnlock()
	if allowAll {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return false
	}
	normalized := strings.ToLower(u.Scheme + "://" + u.Host)
	if _, ok := origins[normalized]; ok {
		return true
	}
	return isSameOriginRequest(r)
}

func (s *Server) pluginMutationsEnabled() bool {
	s.pluginMutationsMu.RLock()
	defer s.pluginMutationsMu.RUnlock()
	return s.enablePluginMutations
}

func (s *Server) setPluginMutationsEnabled(enabled bool) {
	s.pluginMutationsMu.Lock()
	defer s.pluginMutationsMu.Unlock()
	s.enablePluginMutations = enabled
}

func (s *Server) handlePluginMutationToggle(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, 200, map[string]any{"enabled": s.pluginMutationsEnabled()})
	case http.MethodPost:
		var body struct {
			Enabled bool `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			httpError(w, 400, "invalid json: expected {\"enabled\": true|false}")
			return
		}
		s.setPluginMutationsEnabled(body.Enabled)
		writeJSON(w, 200, map[string]any{"enabled": body.Enabled})
	default:
		httpError(w, 405, "method not allowed")
	}
}

func (s *Server) handleDashboardSession(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if !s.hasUsers() {
			token, _ := s.requestToken(r)
			if s.validateToken(token) {
				writeJSON(w, 200, map[string]any{"authenticated": true, "legacy_mode": true})
				return
			}
			// No users in DB: always send the user through account setup regardless
			// of whether token.txt exists. Token auth still works for API/CLI
			// bearer-token calls; it just doesn't appear as a login option here.
			writeJSON(w, 200, map[string]any{
				"setup_required": true,
				"legacy_mode":    false,
			})
			return
		}
		sess := s.validateUserSession(r)
		if sess == nil {
			writeJSON(w, 200, map[string]any{"authenticated": false})
			return
		}
		writeJSON(w, 200, map[string]any{"authenticated": true, "username": sess.Username, "role": sess.Role})
	case http.MethodPost:
		if s.hasUsers() {
			httpError(w, 410, "use POST /api/auth/login")
			return
		}
		// Legacy token mode
		var body struct {
			Token string `json:"token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			httpError(w, 400, "invalid json")
			return
		}
		if !s.validateToken(body.Token) {
			httpError(w, 403, "invalid token")
			return
		}
		s.setDashboardSessionCookie(w, r, strings.TrimSpace(body.Token))
		writeJSON(w, 200, map[string]any{"authenticated": true})
	case http.MethodDelete:
		if s.hasUsers() {
			token, _ := s.requestToken(r)
			if token != "" {
				_, _ = s.db.Exec(`DELETE FROM user_sessions WHERE token IN (?, ?)`, token, storedSessionToken(token))
			}
		}
		s.clearDashboardSessionCookie(w, r)
		writeJSON(w, 200, map[string]any{"authenticated": false})
	default:
		httpError(w, 405, "method not allowed")
	}
}

func userRoleAllowed(role string, allowedRoles []string) bool {
	if len(allowedRoles) == 0 {
		return true
	}
	role = normalizeUserRole(role)
	for _, allowed := range allowedRoles {
		if role == normalizeUserRole(allowed) {
			return true
		}
	}
	return false
}

func isReadOnlyMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	default:
		return false
	}
}

func (s *Server) authorize(next http.HandlerFunc, allowedRoles []string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Requests arriving over the Unix socket are pre-authenticated by
		// filesystem ACL (socket mode 0600, owned by the server process user).
		if r.Context().Value(ctxKeySocket) == true {
			next(w, r)
			return
		}
		if s.hasUsers() {
			// New user-session auth.
			sess := s.validateUserSession(r)
			if sess == nil {
				httpError(w, 401, "unauthorized")
				return
			}
			_, source := s.requestToken(r)
			if source == "cookie" && requiresSameOrigin(r.Method) && !isSameOriginRequest(r) {
				httpError(w, 403, "origin check failed")
				return
			}
			if !userRoleAllowed(sess.Role, allowedRoles) {
				httpError(w, 403, "insufficient role")
				return
			}
			next(w, r)
			return
		}
		// Legacy token auth (backward compat for installs without user accounts).
		token, source := s.requestToken(r)
		if token == "" {
			httpError(w, 401, "missing token")
			return
		}
		if !s.validateToken(token) {
			httpError(w, 403, "invalid token")
			return
		}
		if source == "cookie" && requiresSameOrigin(r.Method) && !isSameOriginRequest(r) {
			httpError(w, 403, "origin check failed")
			return
		}
		next(w, r)
	}
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return s.authorize(next, nil)
}

func (s *Server) authWithRoles(allowedRoles ...string) func(http.HandlerFunc) http.HandlerFunc {
	return func(next http.HandlerFunc) http.HandlerFunc {
		return s.authorize(next, allowedRoles)
	}
}

func (s *Server) authByMethod(readRoles []string, writeRoles []string) func(http.HandlerFunc) http.HandlerFunc {
	return func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			allowedRoles := writeRoles
			if isReadOnlyMethod(r.Method) {
				allowedRoles = readRoles
			}
			s.authorize(next, allowedRoles)(w, r)
		}
	}
}

// ─── User auth helpers ────────────────────────────────────────────────────────

func (s *Server) hasUsers() bool {
	var count int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&count)
	return count > 0
}

func (s *Server) validateUserSession(r *http.Request) *UserSession {
	token, _ := s.requestToken(r)
	if token == "" {
		return nil
	}
	var sess UserSession
	var expiresAt, lastSeenAt int64
	var kind string
	err := s.db.QueryRow(
		`SELECT us.token, us.user_id, u.username, u.role, us.expires_at, us.last_seen_at, us.kind
		 FROM user_sessions us JOIN users u ON u.id = us.user_id
		 WHERE us.token IN (?, ?) AND us.expires_at>?`,
		token, storedSessionToken(token), time.Now().UnixMilli(),
	).Scan(&sess.Token, &sess.UserID, &sess.Username, &sess.Role, &expiresAt, &lastSeenAt, &kind)
	if err != nil {
		return nil
	}
	now := time.Now()
	idleLimit := 12 * time.Hour
	if kind == "dashboard" {
		idleLimit = 30 * time.Minute
	} else if kind == "cli" {
		idleLimit = 7 * 24 * time.Hour
	}
	if lastSeenAt > 0 && now.Sub(time.UnixMilli(lastSeenAt)) > idleLimit {
		_, _ = s.db.Exec(`DELETE FROM user_sessions WHERE token=?`, sess.Token)
		return nil
	}
	if lastSeenAt == 0 || now.Sub(time.UnixMilli(lastSeenAt)) >= time.Minute {
		_, _ = s.db.Exec(`UPDATE user_sessions SET last_seen_at=? WHERE token=?`, now.UnixMilli(), sess.Token)
	}
	sess.Token = token
	return &sess
}

// slidingWindowCount prunes hits[key] to only entries within window (evicting
// stale keys opportunistically once the map grows large) and returns how
// many remain.
func slidingWindowCount(hits map[string][]time.Time, key string, window time.Duration) int {
	cutoff := time.Now().Add(-window)
	if len(hits) > 4096 {
		for k, v := range hits {
			if len(v) == 0 || !v[len(v)-1].After(cutoff) {
				delete(hits, k)
			}
		}
	}
	var recent []time.Time
	for _, t := range hits[key] {
		if t.After(cutoff) {
			recent = append(recent, t)
		}
	}
	hits[key] = recent
	return len(recent)
}

func loginClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		return strings.TrimSpace(r.RemoteAddr)
	}
	return host
}

const (
	loginRateWindow = 15 * time.Minute
	loginMaxPerIP   = 20
	loginMaxPerUser = 10
)

// ensureLoginRateMaps lazily initializes the throttle maps for servers built
// via a bare struct literal (tests) rather than the production constructor.
// Callers must hold s.loginRateMu.
func (s *Server) ensureLoginRateMaps() {
	if s.loginHitsByIP == nil {
		s.loginHitsByIP = make(map[string][]time.Time)
	}
	if s.loginHitsByUser == nil {
		s.loginHitsByUser = make(map[string][]time.Time)
	}
}

// loginRateLimited reports whether either the source IP or the username has
// already hit its failed-login budget for the current window. It only reads
// state — call recordLoginFailure to add to it — so a burst of successful
// logins never counts against the budget.
func (s *Server) loginRateLimited(r *http.Request, username string) bool {
	s.loginRateMu.Lock()
	defer s.loginRateMu.Unlock()
	s.ensureLoginRateMaps()
	if slidingWindowCount(s.loginHitsByIP, loginClientIP(r), loginRateWindow) >= loginMaxPerIP {
		return true
	}
	if slidingWindowCount(s.loginHitsByUser, strings.ToLower(username), loginRateWindow) >= loginMaxPerUser {
		return true
	}
	return false
}

// recordLoginFailure throttles brute-forcing by source IP and by username
// (OWASP recommends throttling over permanent account lockout, since lockout
// is itself a denial-of-service on the legitimate user — so this only ever
// slows attempts down within a rolling window, never disables an account).
func (s *Server) recordLoginFailure(r *http.Request, username string) {
	s.loginRateMu.Lock()
	defer s.loginRateMu.Unlock()
	s.ensureLoginRateMaps()
	now := time.Now()
	ip := loginClientIP(r)
	s.loginHitsByIP[ip] = append(s.loginHitsByIP[ip], now)
	user := strings.ToLower(username)
	s.loginHitsByUser[user] = append(s.loginHitsByUser[user], now)
}

func (s *Server) createUserSession(userID string) (string, error) {
	return s.createUserSessionKind(userID, "dashboard")
}

func (s *Server) createUserSessionKind(userID, kind string) (string, error) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	duration := 12 * time.Hour
	if kind == "cli" {
		duration = 30 * 24 * time.Hour
	} else {
		kind = "dashboard"
	}
	token := newID() + newID() // 64 hex chars
	now := time.Now()
	_, err := s.db.Exec(
		`INSERT INTO user_sessions (token, user_id, created_at, expires_at, last_seen_at, kind) VALUES (?, ?, ?, ?, ?, ?)`,
		storedSessionToken(token), userID, now.UnixMilli(), now.Add(duration).UnixMilli(), now.UnixMilli(), kind,
	)
	return token, err
}

func storedSessionToken(token string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(token)))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (s *Server) userPermissions(userID string) ([]UserPermission, error) {
	rows, err := s.db.Query(
		`SELECT user_id, app, env, role FROM user_permissions WHERE user_id=? ORDER BY app, env`,
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]UserPermission, 0, 8)
	for rows.Next() {
		var perm UserPermission
		if err := rows.Scan(&perm.UserID, &perm.App, &perm.Env, &perm.Role); err != nil {
			continue
		}
		perm.App = strings.TrimSpace(perm.App)
		perm.Env = string(normalizeDeployEnv(perm.Env))
		perm.Role = normalizeUserRole(perm.Role)
		if perm.App == "" {
			continue
		}
		if perm.Env == "" {
			perm.Env = "*"
		}
		out = append(out, perm)
	}
	return out, nil
}

func normalizeUserPermissions(perms []UserPermission) []UserPermission {
	seen := map[string]UserPermission{}
	for _, perm := range perms {
		perm.App = strings.TrimSpace(perm.App)
		perm.Env = strings.TrimSpace(perm.Env)
		if perm.App == "" {
			continue
		}
		if perm.Env == "" {
			perm.Env = "*"
		}
		if perm.Env != "*" {
			perm.Env = string(normalizeDeployEnv(perm.Env))
		}
		if perm.Env == "" {
			continue
		}
		perm.Role = normalizeUserRole(perm.Role)
		key := perm.App + "\x00" + perm.Env
		if existing, ok := seen[key]; !ok || roleRank(perm.Role) > roleRank(existing.Role) {
			seen[key] = perm
		}
	}
	out := make([]UserPermission, 0, len(seen))
	for _, perm := range seen {
		out = append(out, perm)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].App == out[j].App {
			return out[i].Env < out[j].Env
		}
		return out[i].App < out[j].App
	})
	return out
}

func (s *Server) replaceUserPermissions(userID string, perms []UserPermission) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM user_permissions WHERE user_id=?`, userID); err != nil {
		_ = tx.Rollback()
		return err
	}
	perms = normalizeUserPermissions(perms)
	for _, perm := range perms {
		if _, err := tx.Exec(
			`INSERT INTO user_permissions (user_id, app, env, role) VALUES (?, ?, ?, ?)`,
			userID, perm.App, perm.Env, perm.Role,
		); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func (s *Server) userHasScopedPermissions(userID string) bool {
	var count int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM user_permissions WHERE user_id=?`, userID).Scan(&count)
	return count > 0
}

func (s *Server) scopedLaneRole(userID string, app string, env DeployEnv) string {
	rows, err := s.db.Query(
		`SELECT role FROM user_permissions
		 WHERE user_id=?
		   AND (app=? OR app='*')
		   AND (env=? OR env='*')`,
		userID, app, string(env),
	)
	if err != nil {
		return ""
	}
	defer rows.Close()
	best := ""
	for rows.Next() {
		var role string
		if err := rows.Scan(&role); err != nil {
			continue
		}
		role = normalizeUserRole(role)
		if roleRank(role) > roleRank(best) {
			best = role
		}
	}
	return best
}

func (s *Server) effectiveLaneRole(sess *UserSession, app string, env DeployEnv) string {
	if sess == nil {
		return ""
	}
	if normalizeUserRole(sess.Role) == "owner" {
		return "owner"
	}
	if role := s.scopedLaneRole(sess.UserID, app, env); role != "" {
		return role
	}
	if s.userHasScopedPermissions(sess.UserID) {
		return ""
	}
	return normalizeUserRole(sess.Role)
}

func (s *Server) laneAccessAllowed(sess *UserSession, app string, env DeployEnv, requiredRole string) bool {
	if sess == nil {
		return false
	}
	return roleAtLeast(s.effectiveLaneRole(sess, app, env), requiredRole)
}

func (s *Server) requireLaneAccess(w http.ResponseWriter, r *http.Request, app string, env DeployEnv, requiredRole string) (*UserSession, bool) {
	if !s.hasUsers() {
		return nil, true
	}
	// Unix-socket requests are authenticated by the socket's file permissions,
	// the same rule authorize applies to them.
	if r != nil && r.Context().Value(ctxKeySocket) == true {
		return nil, true
	}
	sess := s.validateUserSession(r)
	if sess == nil {
		httpError(w, 401, "unauthorized")
		return nil, false
	}
	if !s.laneAccessAllowed(sess, app, env, requiredRole) {
		httpError(w, 403, "insufficient app access")
		return sess, false
	}
	return sess, true
}

// ─── Auth endpoints ───────────────────────────────────────────────────────────

// POST /api/auth/setup — create first owner account (only when no users exist).
func (s *Server) handleAuthSetup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, 405, "method not allowed")
		return
	}
	// The first account becomes owner. Serialize the check + insert so two
	// concurrent setup requests cannot both cross the empty-user boundary.
	s.authSetupMu.Lock()
	defer s.authSetupMu.Unlock()
	if s.hasUsers() {
		httpError(w, 409, "already set up")
		return
	}
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, 400, "invalid json")
		return
	}
	body.Username = strings.TrimSpace(body.Username)
	if body.Username == "" || len(body.Password) < 8 {
		httpError(w, 400, "username required; password must be at least 8 characters")
		return
	}
	hash, err := hashPassword(body.Password)
	if err != nil {
		httpError(w, 500, "failed to hash password")
		return
	}
	id := newID()
	if _, err = s.db.Exec(
		`INSERT INTO users (id, username, password_hash, role, created_at) VALUES (?, ?, ?, 'owner', ?)`,
		id, body.Username, hash, time.Now().UnixMilli(),
	); err != nil {
		httpError(w, 500, "failed to create user")
		return
	}
	token, err := s.createUserSession(id)
	if err != nil {
		httpError(w, 500, "user created but session failed")
		return
	}
	s.setDashboardSessionCookie(w, r, token)
	writeJSON(w, 200, map[string]any{"username": body.Username, "role": "owner"})
}

// POST /api/auth/login
func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, 405, "method not allowed")
		return
	}
	if !s.hasUsers() {
		writeJSON(w, 200, map[string]any{"setup_required": true})
		return
	}
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
		CLIPort  int    `json:"cli_port,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, 400, "invalid json")
		return
	}
	username := strings.TrimSpace(body.Username)
	if s.loginRateLimited(r, username) {
		s.auditLog("anonymous", "auth.login_throttled", username, "")
		time.Sleep(300 * time.Millisecond)
		httpError(w, 429, "too many attempts, try again later")
		return
	}
	var u User
	err := s.db.QueryRow(
		`SELECT id, username, password_hash, role FROM users WHERE username=?`,
		username,
	).Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role)
	validPassword, upgradeHash := verifyPassword(body.Password, u.PasswordHash)
	if err != nil || !validPassword {
		s.recordLoginFailure(r, username)
		s.auditLog("anonymous", "auth.login_failed", username, "")
		time.Sleep(300 * time.Millisecond) // slow down brute-force
		httpError(w, 403, "invalid credentials")
		return
	}
	if upgradeHash {
		if nextHash, hashErr := hashPassword(body.Password); hashErr == nil {
			_, _ = s.db.Exec(`UPDATE users SET password_hash=? WHERE id=? AND password_hash=?`, nextHash, u.ID, u.PasswordHash)
		}
	}
	token, err := s.createUserSessionKind(u.ID, "dashboard")
	if err != nil {
		httpError(w, 500, "session error")
		return
	}
	s.setDashboardSessionCookie(w, r, token)
	s.auditLog(u.Username, "auth.login", u.Username, "dashboard")
	resp := map[string]any{"username": u.Username, "role": u.Role}
	// CLI browser flow: if cli_port given, generate a short-lived auth code
	// that the CLI can exchange for a bearer token.
	if body.CLIPort > 0 {
		if cliResp, err := s.createCLIAuthResponse(u.ID, u.Username, u.Role, body.CLIPort); err == nil {
			for k, v := range cliResp {
				resp[k] = v
			}
		}
	}
	writeJSON(w, 200, resp)
}

// GET /api/auth/me
func (s *Server) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, 405, "method not allowed")
		return
	}
	if !s.hasUsers() {
		writeJSON(w, 200, map[string]any{"setup_required": true})
		return
	}
	sess := s.validateUserSession(r)
	if sess == nil {
		writeJSON(w, 200, map[string]any{"authenticated": false})
		return
	}
	writeJSON(w, 200, map[string]any{"authenticated": true, "username": sess.Username, "role": sess.Role})
}

func (s *Server) createCLIAuthResponse(userID string, username string, role string, cliPort int) (map[string]any, error) {
	if cliPort <= 0 || cliPort > 65535 {
		return nil, fmt.Errorf("invalid cli port")
	}
	code := newID() + newID()
	if _, err := s.db.Exec(
		`INSERT INTO auth_codes (code, user_id, created_at, expires_at) VALUES (?, ?, ?, ?)`,
		code, userID, time.Now().UnixMilli(), time.Now().Add(5*time.Minute).UnixMilli(),
	); err != nil {
		return nil, err
	}
	return map[string]any{
		"cli_code": code,
		"cli_redirect": fmt.Sprintf("http://127.0.0.1:%d/callback?code=%s&user=%s&role=%s",
			cliPort, code, url.QueryEscape(username), url.QueryEscape(role)),
	}, nil
}

// POST /api/auth/cli/start — mint a short-lived auth code from an existing signed-in browser session.
func (s *Server) handleAuthCLIStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, 405, "method not allowed")
		return
	}
	if !s.hasUsers() {
		writeJSON(w, 200, map[string]any{"setup_required": true})
		return
	}
	sess := s.validateUserSession(r)
	if sess == nil {
		httpError(w, 401, "unauthorized")
		return
	}
	var body struct {
		CLIPort int `json:"cli_port"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, 400, "invalid json")
		return
	}
	resp, err := s.createCLIAuthResponse(sess.UserID, sess.Username, sess.Role, body.CLIPort)
	if err != nil {
		httpError(w, 400, err.Error())
		return
	}
	resp["username"] = sess.Username
	resp["role"] = sess.Role
	writeJSON(w, 200, resp)
}

// POST /api/auth/cli/exchange — exchange a short-lived auth code for a bearer token.
func (s *Server) handleAuthCLIExchange(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, 405, "method not allowed")
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Code == "" {
		httpError(w, 400, "invalid request")
		return
	}
	var userID string
	var expiresAt int64
	if err := s.db.QueryRow(
		`SELECT user_id, expires_at FROM auth_codes WHERE code=?`, body.Code,
	).Scan(&userID, &expiresAt); err != nil || time.Now().UnixMilli() > expiresAt {
		httpError(w, 403, "invalid or expired code")
		return
	}
	_, _ = s.db.Exec(`DELETE FROM auth_codes WHERE code=?`, body.Code)
	var u User
	if err := s.db.QueryRow(
		`SELECT id, username, role FROM users WHERE id=?`, userID,
	).Scan(&u.ID, &u.Username, &u.Role); err != nil {
		httpError(w, 500, "user lookup failed")
		return
	}
	token, err := s.createUserSessionKind(u.ID, "cli")
	if err != nil {
		httpError(w, 500, "session error")
		return
	}
	s.auditLog(u.Username, "auth.cli_token", u.Username, "issued")
	writeJSON(w, 200, map[string]any{"token": token, "username": u.Username, "role": u.Role})
}

// GET /api/sync/pull/{app}/{env}/{branch} — download current workspace as tar.
func (s *Server) handleSyncPull(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, 405, "method not allowed")
		return
	}
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/api/sync/pull/"), "/", 3)
	if len(parts) < 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		httpError(w, 400, "usage: /api/sync/pull/{app}/{env}/{branch}")
		return
	}
	appName, envStr, branch := parts[0], parts[1], parts[2]
	workspace := filepath.Join(s.workspacesDir, fmt.Sprintf("%s__%s__%s", safe(appName), safe(envStr), safe(branch)))
	repoDir := filepath.Join(workspace, "repo")
	if _, err := os.Stat(repoDir); err != nil {
		httpError(w, 404, "no workspace found for this app/env/branch — deploy first")
		return
	}
	wsVersion := ""
	if st, err := s.getAppState(appName, DeployEnv(envStr), branch); err == nil && st != nil {
		wsVersion = st.RepoHash
	}
	w.Header().Set("Content-Type", "application/x-tar")
	w.Header().Set("X-Workspace-Version", wsVersion)
	tw := tar.NewWriter(w)
	_ = filepath.Walk(repoDir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(repoDir, p)
		rel = filepath.ToSlash(rel)
		if shouldIgnoreRepoPath(rel) {
			return nil
		}
		data, readErr := os.ReadFile(p)
		if readErr != nil {
			return nil
		}
		_ = tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg,
			Name:     rel,
			Mode:     0644,
			Size:     int64(len(data)),
			ModTime:  info.ModTime(),
		})
		_, _ = tw.Write(data)
		return nil
	})
	_ = tw.Close()
}

// ─── Password hashing (Argon2id, with legacy PBKDF2 verification) ─────────────
//
// New hashes use Argon2id per OWASP guidance (19 MiB memory, 2 passes, 1 lane),
// prefixed "argon2id:". Old hashes are the legacy "salt:hash" PBKDF2-SHA256
// format (100k iterations) and remain verifiable but are upgraded to Argon2id
// on next successful login.

const (
	argon2Memory  = 19 * 1024 // KiB
	argon2Time    = 2
	argon2Threads = 1
	argon2KeyLen  = 32
	pwHashIter    = 100_000
)

func hashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	h := argon2.IDKey([]byte(password), salt, argon2Time, argon2Memory, argon2Threads, argon2KeyLen)
	return "argon2id:" + hex.EncodeToString(salt) + ":" + hex.EncodeToString(h), nil
}

// verifyPassword checks password against stored, which may be either the
// current "argon2id:salt:hash" format or the legacy "salt:hash" PBKDF2
// format. It returns whether the password is valid and whether the caller
// should re-hash and persist an upgraded hash (true for legacy hashes).
func verifyPassword(password, stored string) (valid bool, needsUpgrade bool) {
	if rest, ok := strings.CutPrefix(stored, "argon2id:"); ok {
		parts := strings.SplitN(rest, ":", 2)
		if len(parts) != 2 {
			return false, false
		}
		salt, err := hex.DecodeString(parts[0])
		if err != nil {
			return false, false
		}
		expected, err2 := hex.DecodeString(parts[1])
		if err2 != nil {
			return false, false
		}
		got := argon2.IDKey([]byte(password), salt, argon2Time, argon2Memory, argon2Threads, uint32(len(expected)))
		return subtle.ConstantTimeCompare(got, expected) == 1, false
	}
	return checkLegacyPassword(password, stored), true
}

func checkLegacyPassword(password, stored string) bool {
	parts := strings.SplitN(stored, ":", 2)
	if len(parts) != 2 {
		return false
	}
	salt, err := hex.DecodeString(parts[0])
	if err != nil {
		return false
	}
	expected, err2 := hex.DecodeString(parts[1])
	if err2 != nil {
		return false
	}
	got := pbkdf2HMACSHA256([]byte(password), salt, pwHashIter)
	return subtle.ConstantTimeCompare(got, expected) == 1
}

// pbkdf2HMACSHA256 is a single-block PBKDF2 with HMAC-SHA256 as the PRF.
// Using stdlib only (no golang.org/x/crypto dependency).
func pbkdf2HMACSHA256(password, salt []byte, iter int) []byte {
	mac := hmac.New(sha256.New, password)
	mac.Write(salt)
	mac.Write([]byte{0, 0, 0, 1})
	u := mac.Sum(nil)
	out := make([]byte, len(u))
	copy(out, u)
	for i := 1; i < iter; i++ {
		mac.Reset()
		mac.Write(u)
		u = mac.Sum(nil)
		for j := range out {
			out[j] ^= u[j]
		}
	}
	return out
}

func (s *Server) withCORS(next http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Session proxy is a transparent reverse proxy for user apps. Relay's
		// CSP and CORS rules are the dashboard's, and preflights are the app's.
		if r.URL.Path == "/api/edge/session-proxy" {
			next.ServeHTTP(w, r)
			return
		}
		setControlSecurityHeaders(w, r)
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		s.corsMu.RLock()
		allowAll := s.allowAllCORS
		s.corsMu.RUnlock()
		if origin != "" && s.isOriginAllowed(r) {
			if allowAll {
				w.Header().Set("Access-Control-Allow-Origin", "*")
			} else {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Add("Vary", "Origin")
				w.Header().Set("Access-Control-Allow-Credentials", "true")
			}
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Relay-Token, X-Requested-With")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		}
		if r.Method == http.MethodOptions {
			if origin != "" && !s.isOriginAllowed(r) {
				httpError(w, 403, "origin not allowed")
				return
			}
			w.WriteHeader(204)
			return
		}
		next.ServeHTTP(w, r)
	}
}

func setControlSecurityHeaders(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
	w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; base-uri 'self'; frame-ancestors 'none'; object-src 'none'; img-src 'self' data: blob:; font-src 'self' data: https://fonts.gstatic.com; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; script-src 'self' 'unsafe-inline'; connect-src 'self' https: ws: wss:; form-action 'self' https://github.com")
	if isHTTPSRequest(r) {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000")
	}
}

// ---------------------- Sync helpers ----------------------

func (s *Server) getSession(id string) *SyncSession {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	return s.syncSessions[id]
}

func applySyncUpdates(sess *SyncSession) error {
	// Delete files requested
	for _, rel := range sess.DeleteList {
		rel = filepath.ToSlash(strings.TrimPrefix(rel, "./"))
		if rel == "" || !isSafeRelPath(rel) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(sess.RepoDir, filepath.FromSlash(rel)))
	}

	// Copy staging into repo (overwrite)
	err := filepath.Walk(sess.StagingDir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(sess.StagingDir, p)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		dst := filepath.Join(sess.RepoDir, filepath.FromSlash(rel))
		if info.IsDir() {
			return os.MkdirAll(dst, 0755)
		}
		// file
		if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
			return err
		}
		return copyFile(p, dst, info.Mode())
	})
	if err != nil {
		return err
	}

	// Remove staging dir
	_ = os.RemoveAll(sess.StagingDir)
	return nil
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}

	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	_ = os.Chmod(dst, mode)
	if info, err := os.Stat(src); err == nil {
		_ = os.Chtimes(dst, info.ModTime(), info.ModTime())
	}
	return nil
}

// ---------------------- DB ----------------------

// ─── Audit log ───────────────────────────────────────────────────────────────

func (s *Server) auditLog(actor, action, target, detail string) {
	_, _ = s.db.Exec(
		`INSERT INTO audit_log (ts, actor, action, target, detail) VALUES (?, ?, ?, ?, ?)`,
		time.Now().UnixMilli(), actor, action, target, detail,
	)
}

// GET /api/audit — returns recent audit entries (owner only)
func (s *Server) handleAuditLog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, 405, "method not allowed")
		return
	}
	limit := 200
	if lStr := r.URL.Query().Get("limit"); lStr != "" {
		if l, err := strconv.Atoi(lStr); err == nil && l > 0 && l <= 1000 {
			limit = l
		}
	}
	rows, err := s.db.Query(
		`SELECT id, ts, actor, action, target, detail FROM audit_log ORDER BY ts DESC LIMIT ?`, limit,
	)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	defer rows.Close()
	type entry struct {
		ID     int64  `json:"id"`
		TS     int64  `json:"ts"`
		Actor  string `json:"actor"`
		Action string `json:"action"`
		Target string `json:"target"`
		Detail string `json:"detail"`
	}
	out := []entry{}
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.ID, &e.TS, &e.Actor, &e.Action, &e.Target, &e.Detail); err != nil {
			continue
		}
		out = append(out, e)
	}
	writeJSON(w, 200, out)
}

// ─── Build numbering ─────────────────────────────────────────────────────────

// nextBuildNumber returns the next sequential build number for an app.
func (s *Server) nextBuildNumber(app string) int {
	var n int
	_ = s.db.QueryRow(
		`SELECT COALESCE(MAX(build_number), 0) + 1 FROM deploys WHERE app=?`, app,
	).Scan(&n)
	if n < 1 {
		n = 1
	}
	return n
}

// ─── User management API ──────────────────────────────────────────────────────

// GET  /api/users — list users (owner only)
// POST /api/users — create user (owner only)
func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	if !s.hasUsers() {
		httpError(w, 404, "user accounts not enabled")
		return
	}
	sess := s.validateUserSession(r)
	if sess == nil {
		httpError(w, 401, "unauthorized")
		return
	}
	if sess.Role != "owner" {
		httpError(w, 403, "owner role required")
		return
	}

	switch r.Method {
	case http.MethodGet:
		rows, err := s.db.Query(
			`SELECT id, username, role, COALESCE(created_at,0) FROM users ORDER BY created_at ASC`,
		)
		if err != nil {
			httpError(w, 500, err.Error())
			return
		}
		defer rows.Close()
		type userRow struct {
			ID          string           `json:"id"`
			Username    string           `json:"username"`
			Role        string           `json:"role"`
			CreatedAt   int64            `json:"created_at"`
			Permissions []UserPermission `json:"permissions,omitempty"`
		}
		out := []userRow{}
		for rows.Next() {
			var u userRow
			if err := rows.Scan(&u.ID, &u.Username, &u.Role, &u.CreatedAt); err != nil {
				continue
			}
			u.Role = normalizeUserRole(u.Role)
			out = append(out, u)
		}
		rows.Close()
		for i := range out {
			out[i].Permissions, _ = s.userPermissions(out[i].ID)
		}
		writeJSON(w, 200, out)

	case http.MethodPost:
		var body struct {
			Username    string           `json:"username"`
			Password    string           `json:"password"`
			Role        string           `json:"role"`
			Permissions []UserPermission `json:"permissions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			httpError(w, 400, "invalid json")
			return
		}
		body.Username = strings.TrimSpace(body.Username)
		if body.Username == "" || len(body.Password) < 8 {
			httpError(w, 400, "username required; password must be at least 8 characters")
			return
		}
		role := normalizeUserRole(body.Role)
		if role == "viewer" && strings.TrimSpace(body.Role) == "" {
			role = "deployer"
		}
		hash, err := hashPassword(body.Password)
		if err != nil {
			httpError(w, 500, "failed to hash password")
			return
		}
		id := newID()
		tx, err := s.db.Begin()
		if err != nil {
			httpError(w, 500, "db error")
			return
		}
		if _, err = tx.Exec(
			`INSERT INTO users (id, username, password_hash, role, created_at) VALUES (?, ?, ?, ?, ?)`,
			id, body.Username, hash, role, time.Now().UnixMilli(),
		); err != nil {
			_ = tx.Rollback()
			httpError(w, 409, "username already exists")
			return
		}
		perms := normalizeUserPermissions(body.Permissions)
		for i := range perms {
			perms[i].UserID = id
		}
		for _, perm := range perms {
			if _, err = tx.Exec(
				`INSERT INTO user_permissions (user_id, app, env, role) VALUES (?, ?, ?, ?)`,
				id, perm.App, perm.Env, perm.Role,
			); err != nil {
				_ = tx.Rollback()
				httpError(w, 500, "failed to save permissions")
				return
			}
		}
		if err = tx.Commit(); err != nil {
			httpError(w, 500, "db error")
			return
		}
		s.auditLog(sess.Username, "user.create", body.Username, "role="+role)
		writeJSON(w, 200, map[string]any{"id": id, "username": body.Username, "role": role, "permissions": perms})

	default:
		httpError(w, 405, "method not allowed")
	}
}

// DELETE /api/users/{id} — delete a user (owner only)
// PATCH  /api/users/{id} — change role (owner only)
func (s *Server) handleUserByID(w http.ResponseWriter, r *http.Request) {
	if !s.hasUsers() {
		httpError(w, 404, "user accounts not enabled")
		return
	}
	sess := s.validateUserSession(r)
	if sess == nil {
		httpError(w, 401, "unauthorized")
		return
	}
	if sess.Role != "owner" {
		httpError(w, 403, "owner role required")
		return
	}
	userID := strings.TrimPrefix(r.URL.Path, "/api/users/")
	if userID == "" {
		httpError(w, 400, "user id required")
		return
	}

	switch r.Method {
	case http.MethodDelete:
		if userID == sess.UserID {
			httpError(w, 400, "cannot delete your own account")
			return
		}
		var username string
		_ = s.db.QueryRow(`SELECT username FROM users WHERE id=?`, userID).Scan(&username)
		if _, err := s.db.Exec(`DELETE FROM users WHERE id=?`, userID); err != nil {
			httpError(w, 500, err.Error())
			return
		}
		_, _ = s.db.Exec(`DELETE FROM user_sessions WHERE user_id=?`, userID)
		s.auditLog(sess.Username, "user.delete", username, "")
		writeJSON(w, 200, map[string]bool{"ok": true})

	case http.MethodPatch:
		var body struct {
			Role        *string          `json:"role"`
			Permissions []UserPermission `json:"permissions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			httpError(w, 400, "invalid json")
			return
		}
		var username string
		var currentRole string
		if err := s.db.QueryRow(`SELECT username, role FROM users WHERE id=?`, userID).Scan(&username, &currentRole); err != nil {
			httpError(w, 404, "user not found")
			return
		}
		nextRole := normalizeUserRole(currentRole)
		if body.Role != nil {
			nextRole = normalizeUserRole(*body.Role)
			if !validUserRole(nextRole) {
				httpError(w, 400, "role must be owner, admin, deployer, or viewer")
				return
			}
			if _, err := s.db.Exec(`UPDATE users SET role=? WHERE id=?`, nextRole, userID); err != nil {
				httpError(w, 500, err.Error())
				return
			}
		}
		for i := range body.Permissions {
			body.Permissions[i].UserID = userID
		}
		if err := s.replaceUserPermissions(userID, body.Permissions); err != nil {
			httpError(w, 500, "failed to update permissions")
			return
		}
		s.auditLog(sess.Username, "user.role", username, "role="+nextRole)
		writeJSON(w, 200, map[string]any{"id": userID, "role": nextRole, "permissions": normalizeUserPermissions(body.Permissions)})

	default:
		httpError(w, 405, "method not allowed")
	}
}

func (s *Server) setDeployPreviewURL(id, url string) error {
	_, err := s.db.Exec(`UPDATE deploys SET preview_url=? WHERE id=?`, url, id)
	return err
}

func (s *Server) setLatestDeployPreviewURL(app string, env DeployEnv, branch string, previewURL string) error {
	_, err := s.db.Exec(
		`UPDATE deploys
		 SET preview_url=?
		 WHERE id = (
		   SELECT id FROM deploys
		   WHERE app=? AND env=? AND branch=?
		   ORDER BY created_at DESC
		   LIMIT 1
		 )`,
		previewURL, app, string(env), branch,
	)
	return err
}

func previewURLFromConfig(mode string, publicHost string, hostPort int) string {
	if strings.TrimSpace(publicHost) != "" {
		return "https://" + strings.TrimSpace(publicHost)
	}
	if firstNonEmpty(strings.ToLower(strings.TrimSpace(mode)), "port") == "port" && hostPort > 0 {
		return fmt.Sprintf("http://127.0.0.1:%d", hostPort)
	}
	return ""
}

func (s *Server) saveDeployToDB(d *Deploy, req DeployRequest) error {
	d.Source = req.Source
	if req.CommitMessage != "" {
		d.CommitMessage = req.CommitMessage
	}
	if req.DeployedBy != "" {
		d.DeployedBy = req.DeployedBy
	}
	_, err := s.db.Exec(
		`INSERT OR REPLACE INTO deploys
		(id, app, repo_url, branch, commit_sha, env, status, created_at, started_at, ended_at, error, log_path, image_tag, previous_image_tag, preview_url, build_number, deployed_by, commit_message)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.ID, d.App, d.RepoURL, d.Branch, d.CommitSHA, string(d.Env), string(d.Status),
		d.CreatedAt.UnixMilli(),
		timePtrToMillis(d.StartedAt),
		timePtrToMillis(d.EndedAt),
		d.Error, d.LogPath, d.ImageTag, d.PrevImage, d.PreviewURL,
		d.BuildNumber, d.DeployedBy, d.CommitMessage,
	)
	if err != nil {
		return err
	}

	_, err = s.db.Exec(
		`INSERT OR REPLACE INTO deploy_requests
		(id, app, repo_url, branch, commit_sha, env, install_cmd, build_cmd, start_cmd, service_port, host_port, public_host, mode, source)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.ID, req.App, req.RepoURL, req.Branch, req.CommitSHA, string(req.Env),
		req.InstallCmd, req.BuildCmd, req.StartCmd,
		req.ServicePort, req.HostPort, req.PublicHost, req.Mode, req.Source,
	)
	return err
}

func deployNotificationEvent(status DeployStatus) string {
	switch status {
	case StatusQueued:
		return "deploy.queued"
	case StatusRunning:
		return "deploy.started"
	case StatusSuccess:
		return "deploy.succeeded"
	case StatusFailed:
		return "deploy.failed"
	default:
		return "deploy.updated"
	}
}

func (s *Server) emitDeployNotificationsByID(deployID string) {
	deploy, err := s.getDeployFromDB(deployID)
	if err != nil || deploy == nil {
		return
	}
	st, _ := s.getAppState(deploy.App, deploy.Env, deploy.Branch)
	if st == nil {
		return
	}
	payload := map[string]any{
		"deploy": map[string]any{
			"id":             deploy.ID,
			"app":            deploy.App,
			"env":            deploy.Env,
			"branch":         deploy.Branch,
			"status":         deploy.Status,
			"commit_sha":     deploy.CommitSHA,
			"commit_message": deploy.CommitMessage,
			"build_number":   deploy.BuildNumber,
			"preview_url":    deploy.PreviewURL,
			"deployed_by":    deploy.DeployedBy,
			"created_at":     deploy.CreatedAt.UnixMilli(),
			"started_at":     timePtrToMillis(deploy.StartedAt),
			"ended_at":       timePtrToMillis(deploy.EndedAt),
			"error":          deploy.Error,
		},
		"lane": map[string]any{
			"public_host":           st.PublicHost,
			"traffic_split_percent": st.TrafficSplitPercent,
			"rollout_status":        st.RolloutStatus,
			"active_slot":           st.ActiveSlot,
			"standby_slot":          st.StandbySlot,
		},
	}
	s.notifyLane(st, deployNotificationEvent(deploy.Status), deployNotificationText(deploy), payload)
}

func (s *Server) updateDeployStatus(id string, status DeployStatus, errMsg string, started, ended *time.Time, imageTag, prevImg string) error {
	_, err := s.db.Exec(
		`UPDATE deploys SET status=?, error=?, started_at=?, ended_at=?, image_tag=?, previous_image_tag=? WHERE id=?`,
		string(status), errMsg, timePtrToMillis(started), timePtrToMillis(ended), imageTag, prevImg, id,
	)
	if err == nil {
		s.broadcastSnapshot()
		s.emitDeployNotificationsByID(id)
		s.emitGitHubDeployStatusAsync(id)
	}
	return err
}

func failDeploy(s *Server, d *Deploy, err error, msg string) {
	end := time.Now()
	d.Status = StatusFailed
	d.EndedAt = &end
	d.Error = msg
	if dbErr := s.updateDeployStatus(d.ID, d.Status, d.Error, d.StartedAt, d.EndedAt, "", ""); dbErr != nil {
		fmt.Fprintf(os.Stderr, "failDeploy updateDeployStatus %s: %v\n", d.ID, dbErr)
	}
}

func scanDeployRow(scanner interface {
	Scan(dest ...any) error
}) (*Deploy, error) {
	var d Deploy
	var env, st string
	var created, started, ended sql.NullInt64
	var errTxt sql.NullString
	var img, prev sql.NullString
	var purl string
	if err := scanner.Scan(&d.ID, &d.App, &d.RepoURL, &d.Branch, &d.CommitSHA, &env, &st, &created, &started, &ended, &errTxt, &d.LogPath, &img, &prev, &purl, &d.Source, &d.BuildNumber, &d.DeployedBy, &d.CommitMessage); err != nil {
		return nil, err
	}
	d.Env = DeployEnv(env)
	d.Status = DeployStatus(st)
	d.CreatedAt = millisToTime(created.Int64)
	d.PreviewURL = purl
	if started.Valid {
		t := millisToTime(started.Int64)
		d.StartedAt = &t
	}
	if ended.Valid {
		t := millisToTime(ended.Int64)
		d.EndedAt = &t
	}
	if errTxt.Valid {
		d.Error = errTxt.String
	}
	if img.Valid {
		d.ImageTag = img.String
	}
	if prev.Valid {
		d.PrevImage = prev.String
	}
	return &d, nil
}

func (s *Server) listDeploysFromDB() ([]*Deploy, error) {
	rows, err := s.db.Query(`SELECT d.id, d.app, d.repo_url, d.branch, d.commit_sha, d.env, d.status, d.created_at, d.started_at, d.ended_at, d.error, d.log_path, d.image_tag, d.previous_image_tag, COALESCE(d.preview_url,''), COALESCE(r.source,''), COALESCE(d.build_number,0), COALESCE(d.deployed_by,''), COALESCE(d.commit_message,'')
		FROM deploys d
		LEFT JOIN deploy_requests r ON r.id = d.id
		ORDER BY d.created_at DESC LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []*Deploy{}
	for rows.Next() {
		d, err := scanDeployRow(rows)
		if err != nil {
			continue
		}
		out = append(out, d)
	}
	return out, nil
}

func (s *Server) getDeployFromDB(id string) (*Deploy, error) {
	row := s.db.QueryRow(`SELECT d.id, d.app, d.repo_url, d.branch, d.commit_sha, d.env, d.status, d.created_at, d.started_at, d.ended_at, d.error, d.log_path, d.image_tag, d.previous_image_tag, COALESCE(d.preview_url,''), COALESCE(r.source,''), COALESCE(d.build_number,0), COALESCE(d.deployed_by,''), COALESCE(d.commit_message,'')
		FROM deploys d
		LEFT JOIN deploy_requests r ON r.id = d.id
		WHERE d.id=?`, id)

	d, err := scanDeployRow(row)
	if err != nil {
		return nil, err
	}
	return d, nil
}

func (s *Server) loadDeploysFromDB() error {
	deploys, err := s.listDeploysFromDB()
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range deploys {
		s.deploys[d.ID] = d
	}
	return nil
}

func (s *Server) reconcileStaleDeploysOnStartup() error {
	s.mu.RLock()
	active := make([]*Deploy, 0)
	for _, d := range s.deploys {
		if d != nil && isActiveDeployStatus(d.Status) {
			active = append(active, d)
		}
	}
	s.mu.RUnlock()

	if len(active) == 0 {
		return nil
	}

	now := time.Now()
	for _, d := range active {
		d.Status = StatusFailed
		if d.StartedAt == nil {
			started := now
			d.StartedAt = &started
		}
		ended := now
		d.EndedAt = &ended
		if strings.TrimSpace(d.Error) == "" {
			d.Error = "deploy interrupted by relay restart"
		}
		if err := s.updateDeployStatus(d.ID, d.Status, d.Error, d.StartedAt, d.EndedAt, d.ImageTag, d.PrevImage); err != nil {
			return err
		}
	}

	return nil
}

func (s *Server) saveSessionToDB(sess *SyncSession) error {
	delJSON, _ := json.Marshal(sess.DeleteList)
	_, err := s.db.Exec(
		`INSERT OR REPLACE INTO sync_sessions
		(id, app, branch, env, repo_dir, staging_dir, created_at, delete_list, uploaded_bytes, max_bytes)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sess.ID, sess.App, sess.Branch, string(sess.Env), sess.RepoDir, sess.StagingDir,
		sess.CreatedAt.UnixMilli(), string(delJSON), sess.UploadedBytes, sess.MaxBytes,
	)
	return err
}

func (s *Server) deleteSessionFromDB(id string) error {
	_, err := s.db.Exec(`DELETE FROM sync_sessions WHERE id=?`, id)
	return err
}

func (s *Server) loadSessionsFromDB() error {
	rows, err := s.db.Query(`SELECT id, app, branch, env, repo_dir, staging_dir, created_at, delete_list, uploaded_bytes, max_bytes FROM sync_sessions`)
	if err != nil {
		return err
	}
	defer rows.Close()

	s.syncMu.Lock()
	defer s.syncMu.Unlock()

	for rows.Next() {
		var sess SyncSession
		var envS string
		var created int64
		var delStr sql.NullString
		if err := rows.Scan(&sess.ID, &sess.App, &sess.Branch, &envS, &sess.RepoDir, &sess.StagingDir, &created, &delStr, &sess.UploadedBytes, &sess.MaxBytes); err != nil {
			continue
		}
		sess.Env = DeployEnv(envS)
		sess.CreatedAt = millisToTime(created)
		if delStr.Valid && delStr.String != "" {
			_ = json.Unmarshal([]byte(delStr.String), &sess.DeleteList)
		} else {
			sess.DeleteList = []string{}
		}
		s.syncSessions[sess.ID] = &sess
	}
	return nil
}

// ---------------------- Helpers ----------------------

// validateDeployPublicHosts applies the lane settings host rules to hosts that
// arrive on a deploy request. They are written into the global proxy config,
// so they must be plain hostnames and must not claim the dashboard host.
func (s *Server) validateDeployPublicHosts(r *http.Request, publicHost string, publicHosts []string) error {
	if err := validateProxyHostname(publicHost, "public_host"); err != nil {
		return err
	}
	for _, host := range publicHosts {
		if err := validateProxyHostname(host, "public_hosts"); err != nil {
			return err
		}
	}
	_, hosts := canonicalizePublicHosts(publicHost, publicHosts)
	return validateAppPublicHosts(hosts, normalizedRequestHost(r), s.serverDashboardHost())
}

func validateDeployRequest(req DeployRequest) error {
	if req.App == "" {
		return fmt.Errorf("app required")
	}
	if req.Branch == "" {
		return fmt.Errorf("branch required")
	}
	req.Env = normalizeDeployEnv(string(req.Env))
	if !isKnownDeployEnv(req.Env) {
		return fmt.Errorf("env must be one of: preview, dev, staging, prod (or production; ddev alias accepted)")
	}
	if req.Mode != "" {
		m := strings.ToLower(strings.TrimSpace(req.Mode))
		if m != "port" && m != "traefik" && !directMode(m) {
			return fmt.Errorf("mode must be port, traefik, tcp, udp, tcp+udp, turn or worker")
		}
	}
	if req.TrafficMode != "" {
		tm := normalizeTrafficMode(req.TrafficMode)
		if tm == "" {
			return fmt.Errorf("traffic_mode must be edge or session")
		}
	}
	if req.HostPort < 0 {
		return fmt.Errorf("host_port must be >= 0")
	}
	if req.ServicePort < 0 {
		return fmt.Errorf("service_port must be >= 0")
	}
	if req.WorkspaceBranch != "" && !isKnownDeployEnv(normalizeDeployEnv(string(req.WorkspaceEnv))) {
		return fmt.Errorf("workspace_env required when workspace_branch is set")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func httpError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}

func getenv(k, def string) string {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def
	}
	return v
}

func mustMkdir(p string) {
	_ = os.MkdirAll(p, 0755)
}

func safe(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, " ", "-")
	s = strings.ReplaceAll(s, "/", "-")
	s = strings.ReplaceAll(s, "\\", "-")
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return "x"
	}
	return string(out)
}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func loadOrCreateToken(dataDir string) (string, bool) {
	p := filepath.Join(dataDir, "token.txt")
	if b, err := os.ReadFile(p); err == nil {
		t := strings.TrimSpace(string(b))
		if t != "" {
			return t, false
		}
	}
	// create
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	t := hex.EncodeToString(b)
	_ = os.WriteFile(p, []byte(t+"\n"), 0600)
	return t, true
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func firstNonZero(v, def int) int {
	if v != 0 {
		return v
	}
	return def
}

func defaultTrafficSplitPercent() int {
	return 100
}

func defaultRolloutMinRequests() int {
	return 25
}

func defaultRolloutErrorPercent() float64 {
	return 5
}

func defaultRolloutAssessSeconds() int {
	return 300
}

func normalizeTrafficSplitPercent(value int) int {
	switch {
	case value <= 0:
		return defaultTrafficSplitPercent()
	case value > 100:
		return 100
	default:
		return value
	}
}

func normalizeRolloutMinRequests(value int) int {
	if value <= 0 {
		return defaultRolloutMinRequests()
	}
	return value
}

func normalizeRolloutErrorPercent(value float64) float64 {
	if value <= 0 {
		return defaultRolloutErrorPercent()
	}
	if value > 100 {
		return 100
	}
	return value
}

func normalizeRolloutAssessSeconds(value int) int {
	if value <= 0 {
		return defaultRolloutAssessSeconds()
	}
	return value
}

func normalizeNotificationWebhooks(value string) string {
	lines := strings.Split(value, "\n")
	seen := map[string]struct{}{}
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parsed, err := url.Parse(line)
		if err != nil || parsed.Host == "" {
			continue
		}
		if scheme := strings.ToLower(parsed.Scheme); scheme != "http" && scheme != "https" {
			continue
		}
		line = parsed.String()
		if _, ok := seen[line]; ok {
			continue
		}
		seen[line] = struct{}{}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func notificationWebhookList(value string) []string {
	value = normalizeNotificationWebhooks(value)
	if value == "" {
		return nil
	}
	return strings.Split(value, "\n")
}

func validUserRole(role string) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "owner", "admin", "deployer", "viewer":
		return true
	default:
		return false
	}
}

func normalizeUserRole(role string) string {
	role = strings.ToLower(strings.TrimSpace(role))
	if !validUserRole(role) {
		return "viewer"
	}
	return role
}

func roleRank(role string) int {
	switch normalizeUserRole(role) {
	case "viewer":
		return 1
	case "deployer":
		return 2
	case "admin":
		return 3
	case "owner":
		return 4
	default:
		return 0
	}
}

func roleAtLeast(role string, required string) bool {
	if required == "" {
		return true
	}
	return roleRank(role) >= roleRank(required)
}

func timePtrToMillis(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UnixMilli()
}

func millisToTime(ms int64) time.Time {
	return time.UnixMilli(ms)
}

func isSafeRelPath(rel string) bool {
	rel = filepath.ToSlash(strings.TrimSpace(rel))
	if rel == "" {
		return false
	}
	// No absolute paths
	if strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "\\") {
		return false
	}
	// Clean using path (slash-separated) to avoid platform-specific tricks
	clean := path.Clean(rel)
	if clean == "." {
		return false
	}
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return false
	}
	// Block null bytes or other control chars
	if strings.ContainsAny(clean, "\x00") {
		return false
	}
	return true
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func pathWithinBase(baseDir string, target string) bool {
	if strings.TrimSpace(baseDir) == "" || strings.TrimSpace(target) == "" {
		return false
	}
	baseAbs, err := filepath.Abs(baseDir)
	if err != nil {
		return false
	}
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(baseAbs, targetAbs)
	if err != nil {
		return false
	}
	rel = filepath.Clean(rel)
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func hasPackageDependency(repoDir string, dep string) bool {
	pkg, raw, ok := readPackageManifest(repoDir)
	if !ok {
		return false
	}
	if pkg == nil {
		return strings.Contains(strings.ToLower(raw), `"`+strings.ToLower(dep)+`"`)
	}
	_, ok = pkg.Dependencies[dep]
	if ok {
		return true
	}
	_, ok = pkg.DevDependencies[dep]
	return ok
}

type packageManifest struct {
	PackageManager  string            `json:"packageManager"`
	Scripts         map[string]string `json:"scripts"`
	Dependencies    map[string]any    `json:"dependencies"`
	DevDependencies map[string]any    `json:"devDependencies"`
}

func readPackageManifest(repoDir string) (*packageManifest, string, bool) {
	p := filepath.Join(repoDir, "package.json")
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, "", false
	}
	var pkg packageManifest
	if err := json.Unmarshal(b, &pkg); err != nil {
		return nil, string(b), true
	}
	return &pkg, string(b), true
}

func findFilesByExt(repoDir string, exts ...string) []string {
	allowed := map[string]struct{}{}
	for _, ext := range exts {
		allowed[strings.ToLower(ext)] = struct{}{}
	}
	var out []string
	_ = filepath.Walk(repoDir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(info.Name()))
		if _, ok := allowed[ext]; !ok {
			return nil
		}
		rel, relErr := filepath.Rel(repoDir, p)
		if relErr == nil {
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func readFirstExisting(repoDir string, names ...string) (string, string) {
	for _, name := range names {
		p := filepath.Join(repoDir, name)
		if b, err := os.ReadFile(p); err == nil {
			return name, string(b)
		}
	}
	return "", ""
}

func hasWasmAssets(repoDir string) bool {
	return len(findFilesByExt(repoDir, ".wasm")) > 0
}

func anyPathExists(repoDir string, wantDir bool, paths []string) bool {
	for _, p := range paths {
		if pathExists(repoDir, p, wantDir) {
			return true
		}
	}
	return false
}

func allPathExists(repoDir string, wantDir bool, paths []string) bool {
	for _, p := range paths {
		if !pathExists(repoDir, p, wantDir) {
			return false
		}
	}
	return true
}

func pathExists(repoDir string, rel string, wantDir bool) bool {
	clean := filepath.Clean(rel)
	if filepath.IsAbs(clean) || clean == "." || strings.HasPrefix(clean, "..") {
		return false
	}
	p := filepath.Join(repoDir, clean)
	st, err := os.Stat(p)
	if err != nil {
		return false
	}
	if wantDir {
		return st.IsDir()
	}
	return !st.IsDir()
}

func anyPackageDep(repoDir string, deps []string) bool {
	for _, dep := range deps {
		if hasPackageDependency(repoDir, dep) {
			return true
		}
	}
	return false
}

func allPackageDeps(repoDir string, deps []string) bool {
	for _, dep := range deps {
		if !hasPackageDependency(repoDir, dep) {
			return false
		}
	}
	return true
}

func anyFileExt(repoDir string, exts []string) bool {
	for _, ext := range exts {
		if len(findFilesByExt(repoDir, ext)) > 0 {
			return true
		}
	}
	return false
}

func allFileExt(repoDir string, exts []string) bool {
	for _, ext := range exts {
		if len(findFilesByExt(repoDir, ext)) == 0 {
			return false
		}
	}
	return true
}

func fileHashByAlgo(p string, algo string) (string, error) {
	algo = strings.ToLower(strings.TrimSpace(algo))
	switch algo {
	case "", "sha256":
		return sha256File(p)
	default:
		return "", fmt.Errorf("unsupported hash algo: %s", algo)
	}
}

func sha256File(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func repoFingerprint(repoDir string) string {
	// Content-based fingerprint of build inputs. This is used to reuse a prior
	// artifact when the repo contents are unchanged, so size/modtime alone are
	// not strong enough.
	h := sha256.New()
	_, _ = h.Write([]byte(runtime.GOOS))
	// Reuse a bounded buffer across files instead of allocating each entire
	// source asset alongside the apps already serving traffic on this host.
	buffer := make([]byte, 256*1024)
	_ = filepath.Walk(repoDir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info == nil {
			return nil
		}
		rel, _ := filepath.Rel(repoDir, p)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if shouldIgnoreRepoPath(rel) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if info.IsDir() {
			return nil
		}
		file, openErr := os.Open(p)
		if openErr != nil {
			return nil
		}
		_, _ = h.Write([]byte(rel))
		_, _ = h.Write([]byte{0})
		// Hide File.WriteTo so CopyBuffer uses this shared buffer rather than
		// allocating a second, smaller buffer for every file.
		_, _ = io.CopyBuffer(h, struct{ io.Reader }{file}, buffer)
		_ = file.Close()
		_, _ = h.Write([]byte{0})
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))[:16]
}
