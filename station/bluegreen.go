package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const proxyMagic = "__station_proxy__"

type SlotRecord struct {
	StandbyWeight    int      `json:"standby_weight,omitempty"`
	Journal          string   `json:"journal,omitempty"`
	Generation       uint64   `json:"generation,omitempty"`
	App              string   `json:"app"`
	ProxyPort        int      `json:"proxy_port"`
	PID              int      `json:"pid,omitempty"`
	Transport        string   `json:"transport,omitempty"`
	ActiveUpstreams  []string `json:"active_upstreams,omitempty"`
	StandbyUpstreams []string `json:"standby_upstreams,omitempty"`
	ActiveUpstream   string   `json:"active_upstream,omitempty"`
	StandbyUpstream  string   `json:"standby_upstream,omitempty"`
	ActiveSlot       string   `json:"active_slot,omitempty"`
	StandbySlot      string   `json:"standby_slot,omitempty"`
	TrafficMode      string   `json:"traffic_mode,omitempty"`
	CookieName       string   `json:"cookie_name,omitempty"`
	PublicHost       string   `json:"public_host,omitempty"`
	AuthURL          string   `json:"auth_url,omitempty"`
	SessionURL       string   `json:"session_url,omitempty"`
	SessionToken     string   `json:"session_token,omitempty"`
	AccessPolicy     string   `json:"access_policy,omitempty"`
	IPAllowlist      string   `json:"ip_allowlist,omitempty"`
	TrustForwarded   bool     `json:"trust_forwarded,omitempty"`
	Protocol         int      `json:"protocol,omitempty"`

	Upstream string `json:"upstream,omitempty"`
	Blue     string `json:"blue,omitempty"`
	Green    string `json:"green,omitempty"`
	Active   string `json:"active,omitempty"`
}

type proxyArgs struct {
	App             string
	ProxyPort       int
	ActiveUpstream  string
	StandbyUpstream string
	ActiveSlot      string
	StandbySlot     string
	TrafficMode     string
	CookieName      string
	PublicHost      string
	AuthURL         string
	SessionURL      string
	SessionToken    string
	ClearStandby    bool
	ClearPublicHost bool
}

type proxyTargetMeta struct {
	Slot        string
	Upstream    string
	TrafficMode string
	CookieName  string
}

type proxyTargetKey struct{}

func firstProxyValue(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func normalizeProxySlot(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "blue":
		return "blue"
	case "green":
		return "green"
	default:
		return ""
	}
}

func normalizeProxyTrafficMode(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "session":
		return "session"
	case "", "edge":
		return "edge"
	default:
		return ""
	}
}

func proxyDir(app string) string {
	return filepath.Join(stateBaseDir(), "proxies", app)
}

func proxyConfigPath(app string) string {
	return filepath.Join(proxyDir(app), "proxy.json")
}

func proxyLogPath(app string) string {
	return filepath.Join(proxyDir(app), "proxy.log")
}

func normalizeSlotRecord(rec *SlotRecord) *SlotRecord {
	if rec == nil {
		return nil
	}
	if rec.ActiveUpstream == "" {
		rec.ActiveUpstream = strings.TrimSpace(rec.Upstream)
	}
	rec.ActiveSlot = firstProxyValue(normalizeProxySlot(rec.ActiveSlot), normalizeProxySlot(rec.Active), "blue")
	rec.StandbySlot = normalizeProxySlot(rec.StandbySlot)
	rec.ActiveUpstream = strings.TrimSpace(rec.ActiveUpstream)
	rec.StandbyUpstream = strings.TrimSpace(rec.StandbyUpstream)
	rec.TrafficMode = normalizeProxyTrafficMode(rec.TrafficMode)
	if rec.CookieName == "" {
		rec.CookieName = "station_slot"
	}
	rec.PublicHost = strings.TrimSpace(rec.PublicHost)
	rec.AuthURL = strings.TrimSpace(rec.AuthURL)
	if rec.StandbySlot == rec.ActiveSlot {
		rec.StandbySlot = ""
		rec.StandbyUpstream = ""
	}
	if rec.StandbyUpstream == "" {
		rec.StandbySlot = ""
	}
	return rec
}

func saveSlotRecord(rec *SlotRecord) error {
	if !validProxyApp(rec.App) {
		return fmt.Errorf("invalid proxy app")
	}
	rec = normalizeSlotRecord(rec)
	if err := os.MkdirAll(proxyDir(rec.App), 0755); err != nil {
		return err
	}
	rec.Generation++
	bootstrap := rec
	if rec.PID > 0 && rec.Journal == "" {
		// The listener is known: later generations go to its journal.
		if err := initializeJournal(rec); err != nil {
			return err
		}
		if rec.Journal != "" {
			bootstrap = &SlotRecord{App: rec.App, PID: rec.PID, ProxyPort: rec.ProxyPort, Journal: rec.Journal, Generation: rec.Generation}
		}
	}
	data, _ := json.Marshal(bootstrap)
	// Publish complete records so a concurrent reload cannot see a short write.
	f, err := os.CreateTemp(proxyDir(rec.App), ".slot-*")
	if err != nil {
		return err
	}
	defer func() {
		if f != nil {
			_ = os.Remove(f.Name())
		}
	}()
	_, writeErr := f.Write(data)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(f.Name(), proxyConfigPath(rec.App)); err != nil {
		return err
	}
	f = nil
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, err := os.Open(proxyDir(rec.App))
	if err != nil {
		return err
	}
	defer dir.Close()
	if err = dir.Sync(); err == nil && rec.Journal != "" {
		removeStaleJournals(rec)
	}
	return err
}

func validProxyApp(app string) bool {
	return app != "" && app != "." && app != ".." && !strings.ContainsAny(app, "/\\\x00")
}

func loadSlotRecord(app string) *SlotRecord {
	rec := loadProxyIdentity(app)
	if rec != nil && rec.Journal != "" {
		return readJournal(rec)
	}
	return normalizeSlotRecord(rec)
}

// loadProxyIdentity returns the bootstrap record: which process listens, on
// which port and with which journal. It stays readable when the journal is
// damaged, so a live listener is never mistaken for a missing one.
func loadProxyIdentity(app string) *SlotRecord {
	if !validProxyApp(app) {
		return nil
	}
	data, err := os.ReadFile(proxyConfigPath(app))
	if err != nil {
		return nil
	}
	var rec SlotRecord
	if json.Unmarshal(data, &rec) != nil || rec.App != app {
		return nil
	}
	return &rec
}

func allSlotRecords() []*SlotRecord {
	matches, _ := filepath.Glob(filepath.Join(stateBaseDir(), "proxies", "*", "proxy.json"))
	var out []*SlotRecord
	for _, match := range matches {
		if rec := loadSlotRecord(filepath.Base(filepath.Dir(match))); rec != nil {
			out = append(out, rec)
		}
	}
	return out
}

func parseProxyArgs(args []string) proxyArgs {
	var cfg proxyArgs
	for i := 0; i < len(args); i++ {
		arg := args[i]
		next := func() string {
			if i+1 >= len(args) {
				die("missing value for %s", arg)
			}
			i++
			return args[i]
		}
		switch {
		case arg == "--app":
			cfg.App = next()
		case strings.HasPrefix(arg, "--app="):
			cfg.App = strings.TrimPrefix(arg, "--app=")
		case arg == "--port":
			cfg.ProxyPort, _ = strconv.Atoi(next())
		case strings.HasPrefix(arg, "--port="):
			cfg.ProxyPort, _ = strconv.Atoi(strings.TrimPrefix(arg, "--port="))
		case arg == "--upstream":
			cfg.ActiveUpstream = next()
		case strings.HasPrefix(arg, "--upstream="):
			cfg.ActiveUpstream = strings.TrimPrefix(arg, "--upstream=")
		case arg == "--active-upstream":
			cfg.ActiveUpstream = next()
		case strings.HasPrefix(arg, "--active-upstream="):
			cfg.ActiveUpstream = strings.TrimPrefix(arg, "--active-upstream=")
		case arg == "--standby-upstream":
			cfg.StandbyUpstream = next()
		case strings.HasPrefix(arg, "--standby-upstream="):
			cfg.StandbyUpstream = strings.TrimPrefix(arg, "--standby-upstream=")
		case arg == "--active-slot":
			cfg.ActiveSlot = next()
		case strings.HasPrefix(arg, "--active-slot="):
			cfg.ActiveSlot = strings.TrimPrefix(arg, "--active-slot=")
		case arg == "--standby-slot":
			cfg.StandbySlot = next()
		case strings.HasPrefix(arg, "--standby-slot="):
			cfg.StandbySlot = strings.TrimPrefix(arg, "--standby-slot=")
		case arg == "--traffic-mode":
			cfg.TrafficMode = next()
		case strings.HasPrefix(arg, "--traffic-mode="):
			cfg.TrafficMode = strings.TrimPrefix(arg, "--traffic-mode=")
		case arg == "--cookie-name":
			cfg.CookieName = next()
		case strings.HasPrefix(arg, "--cookie-name="):
			cfg.CookieName = strings.TrimPrefix(arg, "--cookie-name=")
		case arg == "--public-host":
			cfg.PublicHost = next()
		case strings.HasPrefix(arg, "--public-host="):
			cfg.PublicHost = strings.TrimPrefix(arg, "--public-host=")
		case arg == "--auth-url":
			cfg.AuthURL = next()
		case strings.HasPrefix(arg, "--auth-url="):
			cfg.AuthURL = strings.TrimPrefix(arg, "--auth-url=")
		case arg == "--session-url":
			cfg.SessionURL = next()
		case arg == "--session-token":
			cfg.SessionToken = next()
		case arg == "--clear-standby":
			cfg.ClearStandby = true
		case arg == "--clear-public-host":
			cfg.ClearPublicHost = true
		}
	}
	return cfg
}

func isProxyRun() bool {
	return len(os.Args) > 1 && os.Args[1] == proxyMagic
}

func proxyHealthHandler(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok"))
}

func stripProxyHostPort(host string) string {
	host = strings.TrimSpace(strings.ToLower(host))
	if host == "" {
		return ""
	}
	if parsed, err := url.Parse("http://" + host); err == nil && parsed.Hostname() != "" {
		return strings.ToLower(parsed.Hostname())
	}
	return host
}

// proxyAuthorizeRequest asks relayd. Without a clear answer the request is
// refused: a protected lane never opens because relayd is down.
func proxyAuthorizeRequest(cfg *SlotRecord, r *http.Request) (int, string, http.Header) {
	authURL := strings.TrimSpace(cfg.AuthURL)
	if authURL == "" {
		return http.StatusNoContent, "", nil
	}
	req, err := http.NewRequest(http.MethodGet, authURL, nil)
	if err != nil {
		return http.StatusServiceUnavailable, "invalid relay auth url", nil
	}
	req.Header.Set("Cookie", r.Header.Get("Cookie"))
	req.Header.Set("Authorization", r.Header.Get("Authorization"))
	req.Header.Set("X-Relay-Token", r.Header.Get("X-Relay-Token"))
	if ip := edgeClientIP(cfg, r); ip != nil {
		req.Header.Set("X-Forwarded-For", ip.String())
	}
	req.Header.Set("X-Forwarded-Proto", r.Header.Get("X-Forwarded-Proto"))
	req.Header.Set("X-Forwarded-Host", r.Host)
	req.Header.Set("X-Original-Uri", r.URL.RequestURI())
	resp, err := proxyAuthClient.Do(req)
	if err != nil {
		return http.StatusServiceUnavailable, "access check unavailable", nil
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return http.StatusNoContent, "", resp.Header
	}
	if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		return http.StatusServiceUnavailable, "access check unavailable", nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		msg = "request blocked"
	}
	return resp.StatusCode, msg, nil
}

// Weighted selection is per request. Session traffic has its own pinning rules.
var weightedCursor atomic.Uint64

func validateRoute(rec *SlotRecord) error {
	if rec.StandbyWeight < 0 || rec.StandbyWeight > 100 {
		return fmt.Errorf("standby_weight must be between 0 and 100")
	}
	if rec.StandbyWeight > 0 && (rec.StandbyUpstream == "" || rec.StandbySlot == "" || rec.TrafficMode != "edge" || rec.Transport == "tcp") {
		return fmt.Errorf("weighted routing requires two HTTP edge slots")
	}
	if rec.Transport == "tcp" && (rec.AuthURL != "" || rec.AccessPolicy != "" && rec.AccessPolicy != edgePolicyPublic || rec.PublicHost != "" || rec.SessionURL != "") {
		return fmt.Errorf("TCP listeners cannot enforce HTTP access policy")
	}
	for _, pool := range [][]string{{rec.ActiveUpstream}, rec.ActiveUpstreams, rec.StandbyUpstreams} {
		for _, addr := range pool {
			h, p, e := net.SplitHostPort(addr)
			n, err := strconv.Atoi(p)
			if e != nil || h == "" || err != nil || n <= 0 || n > 65535 {
				return fmt.Errorf("invalid proxy upstream")
			}
		}
	}
	if rec.StandbyUpstream != "" {
		_, p, e := net.SplitHostPort(rec.StandbyUpstream)
		n, err := strconv.Atoi(p)
		if e != nil || err != nil || n <= 0 || n > 65535 {
			return fmt.Errorf("invalid standby upstream")
		}
	}
	return nil
}
func proxyTargetForRequest(rec *SlotRecord, r *http.Request) proxyTargetMeta {
	slot := rec.ActiveSlot
	var override string
	if r.URL.RawQuery != "" {
		override = strings.ToLower(strings.TrimSpace(r.URL.Query().Get("__relay_target")))
	}
	if override == "" && rec.StandbyWeight > 0 && rec.StandbyUpstream != "" && (weightedCursor.Add(37)%100) < uint64(rec.StandbyWeight) {
		slot = rec.StandbySlot
	}
	switch override {
	case "new", "live", "active", rec.ActiveSlot:
		slot = rec.ActiveSlot
	case "old", "previous", "standby", "draining", rec.StandbySlot:
		if rec.StandbyUpstream != "" {
			slot = rec.StandbySlot
		}
	default:
		if rec.TrafficMode == "session" && rec.CookieName != "" {
			if cookie, err := r.Cookie(rec.CookieName); err == nil {
				if cookieSlot(cookie.Value) == rec.StandbySlot && rec.StandbyUpstream != "" {
					slot = rec.StandbySlot
				} else if cookieSlot(cookie.Value) == rec.ActiveSlot {
					slot = rec.ActiveSlot
				}
			}
		}
	}

	var upstream string
	if slot == rec.StandbySlot && rec.StandbyUpstream != "" {
		upstream = poolTarget(rec.StandbyUpstream, rec.StandbyUpstreams, &standbyCursor)
	} else {
		upstream = poolTarget(rec.ActiveUpstream, rec.ActiveUpstreams, &activeCursor)
	}
	return proxyTargetMeta{
		Slot:        slot,
		Upstream:    upstream,
		TrafficMode: rec.TrafficMode,
		CookieName:  rec.CookieName,
	}
}

type routeContextKey struct{}

// Publish the parsed URL with its record so an in-flight request always uses
// the session token and endpoint from the same route generation.
type liveProxyRoute struct {
	*SlotRecord
	publicHost string
	session    *url.URL
}

func prepareProxyRoute(rec *SlotRecord) *liveProxyRoute {
	route := &liveProxyRoute{SlotRecord: rec, publicHost: stripProxyHostPort(rec.PublicHost)}
	if rec.TrafficMode == "session" && rec.SessionURL != "" {
		route.session, _ = url.Parse(rec.SessionURL)
	}
	return route
}

func runProxyDaemon() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "proxy daemon: missing app name")
		os.Exit(1)
	}
	app := os.Args[2]

	if err := os.MkdirAll(proxyDir(app), 0755); err == nil {
		if lf, err := os.OpenFile(proxyLogPath(app), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644); err == nil {
			log.SetOutput(lf)
			defer lf.Close()
		}
	}

	waitForChange := proxyChangeWaiter(app)
	rec := loadSlotRecord(app)
	if rec == nil {
		log.Printf("[proxy:%s] missing config", app)
		os.Exit(1)
	}

	addr := net.JoinHostPort(strings.TrimSpace(os.Getenv("STATION_PROXY_BIND")), strconv.Itoa(rec.ProxyPort))
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatal(err)
	}
	defer listener.Close()
	var current atomic.Pointer[liveProxyRoute]
	current.Store(prepareProxyRoute(rec))
	var reloadMu sync.Mutex
	reload := func(expected uint64, candidate *SlotRecord) bool {
		reloadMu.Lock()
		defer reloadMu.Unlock()
		active := current.Load()
		if candidate != nil {
			if expected == active.Generation {
				return reflect.DeepEqual(active.SlotRecord, candidate)
			}
			if candidate.App != app || candidate.PID != os.Getpid() || candidate.ProxyPort != active.ProxyPort || candidate.Transport != active.Transport || candidate.Journal == "" || candidate.Journal != active.Journal || expected != candidate.Generation || expected <= active.Generation {
				return false
			}
			current.Store(prepareProxyRoute(candidate))
			return true
		}
		if expected != 0 && active.Generation >= expected {
			return active.Generation == expected
		}
		fresh := loadSlotRecord(app)
		if fresh == nil {
			return false
		}
		if fresh.Generation > active.Generation || fresh.Generation == 0 && active.Generation == 0 {
			current.Store(prepareProxyRoute(fresh))
		}
		return expected == 0 || current.Load().Generation == expected
	}
	serveProxyControl(app, reload)
	if runtime.GOOS == "linux" {
		// A starter that died before recording this process left an orphan that
		// nothing can manage. Give the port back.
		time.AfterFunc(10*time.Second, func() {
			if id := loadProxyIdentity(app); id == nil || id.PID != os.Getpid() {
				log.Printf("[proxy:%s] listener is not the recorded one; exiting", app)
				os.Exit(1)
			}
		})
	}

	// Fallback path (CLI swaps, older daemons): watch the record file.
	go func() {
		for {
			waitForChange()
			if !reload(0, nil) {
				if _, err := os.Stat(proxyConfigPath(app)); os.IsNotExist(err) {
					os.Exit(0)
				}
				log.Printf("[proxy:%s] invalid record; retaining last known route", app)
			}
		}
	}()

	proxy := &httputil.ReverseProxy{
		Transport:  sessionTransport{proxyTransport},
		BufferPool: &proxyBuffers,
		Director: func(req *http.Request) {
			cfg := req.Context().Value(routeContextKey{}).(*liveProxyRoute)
			meta := proxyTargetForRequest(cfg.SlotRecord, req)
			ctx := context.WithValue(req.Context(), proxyTargetKey{}, meta)
			*req = *req.WithContext(ctx)
			if cfg.TrafficMode == "session" && cfg.SessionURL != "" {
				if target := cfg.session; target != nil {
					original := req.URL.RequestURI()
					req.URL.Scheme, req.URL.Host, req.URL.Path, req.URL.RawQuery = target.Scheme, target.Host, target.Path, target.RawQuery
					req.URL.RawPath = ""
					req.Header.Set("X-Relay-Original-Uri", original)
					req.Header.Set("X-Relay-Edge-Token", cfg.SessionToken)
				}
			} else {
				req.URL.Scheme = "http"
				req.URL.Host = meta.Upstream
			}
			if req.Header.Get("X-Forwarded-Host") == "" {
				req.Header.Set("X-Forwarded-Host", req.Host)
			}
			req.Header.Set("X-Forwarded-For", req.RemoteAddr)
			req.Header.Set("X-Relay-Target", meta.Slot)
			req.Header.Set("X-Relay-Traffic-Mode", meta.TrafficMode)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			meta, _ := r.Context().Value(proxyTargetKey{}).(proxyTargetMeta)
			log.Printf("[proxy:%s] target=%s upstream=%s error=%v", app, meta.Slot, meta.Upstream, err)
			http.Error(w, "upstream unavailable", http.StatusBadGateway)
		},
		ModifyResponse: func(resp *http.Response) error {
			meta, _ := resp.Request.Context().Value(proxyTargetKey{}).(proxyTargetMeta)
			cfg := resp.Request.Context().Value(routeContextKey{}).(*liveProxyRoute)
			resp.Header.Del("X-Powered-By")
			if cfg.TrafficMode != "session" || cfg.SessionURL == "" {
				resp.Header.Set("X-Relay-Target", meta.Slot)
				resp.Header.Set("X-Relay-Traffic-Mode", meta.TrafficMode)
			}
			if meta.TrafficMode == "session" && cfg.SessionURL == "" && meta.CookieName != "" && meta.Slot != "" {
				resp.Header.Add("Set-Cookie", fmt.Sprintf("%s=%s; Path=/; Max-Age=86400; SameSite=Lax", meta.CookieName, meta.Slot))
			}
			return nil
		},
		FlushInterval: -1,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/__relay/health", func(w http.ResponseWriter, r *http.Request) {
		proxyHealthHandler(w)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		cfg := current.Load()
		if cfg.PublicHost != "" && stripProxyHostPort(r.Host) != cfg.publicHost {
			http.NotFound(w, r)
			return
		}
		status, msg, granted := authorizeEdgeRequest(cfg.SlotRecord, r)
		if status != http.StatusNoContent {
			if status == http.StatusServiceUnavailable {
				w.Header().Set("Retry-After", "5")
			}
			http.Error(w, msg, status)
			return
		}
		for _, cookie := range granted.Values("Set-Cookie") {
			w.Header().Add("Set-Cookie", cookie)
		}
		proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), routeContextKey{}, cfg)))
	})

	// STATION_PROXY_BIND restricts the listen address (e.g. 127.0.0.1 when
	// only a local edge proxy should reach the app). Default: all addresses.
	log.Printf("[proxy:%s] listening on %s active=%s standby=%s traffic=%s host=%s", app, addr, rec.ActiveUpstream, rec.StandbyUpstream, rec.TrafficMode, rec.PublicHost)
	if rec.Transport == "tcp" {
		if err := serveStationTCP(listener, func() *SlotRecord { return current.Load().SlotRecord }); err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := http.Serve(listener, mux); err != nil {
		log.Fatalf("[proxy:%s] %v", app, err)
	}
}

func cmdProxyStart(cfg proxyArgs) {
	unlock, lockErr := lockProxy(cfg.App)
	if lockErr != nil {
		die("%v", lockErr)
	}
	defer unlock()
	if cfg.App == "" {
		die("--app is required")
	}
	if old := loadSlotRecord(cfg.App); old != nil && pidAlive(old.PID) {
		die("proxy already running")
	}
	if cfg.ProxyPort == 0 {
		port, err := findFreePort()
		if err != nil {
			die("find free port: %v", err)
		}
		cfg.ProxyPort = port
	}
	cfg.ActiveUpstream = strings.TrimSpace(cfg.ActiveUpstream)
	if cfg.ActiveUpstream == "" {
		die("--active-upstream <host:port> is required")
	}
	if _, err := url.Parse("http://" + cfg.ActiveUpstream); err != nil {
		die("invalid active upstream %q: %v", cfg.ActiveUpstream, err)
	}
	if cfg.StandbyUpstream != "" {
		if _, err := url.Parse("http://" + cfg.StandbyUpstream); err != nil {
			die("invalid standby upstream %q: %v", cfg.StandbyUpstream, err)
		}
	}
	rec := normalizeSlotRecord(&SlotRecord{
		App:             cfg.App,
		ProxyPort:       cfg.ProxyPort,
		ActiveUpstream:  cfg.ActiveUpstream,
		StandbyUpstream: strings.TrimSpace(cfg.StandbyUpstream),
		ActiveSlot:      firstProxyValue(normalizeProxySlot(cfg.ActiveSlot), "blue"),
		StandbySlot:     normalizeProxySlot(cfg.StandbySlot),
		TrafficMode:     firstProxyValue(normalizeProxyTrafficMode(cfg.TrafficMode), "edge"),
		CookieName:      firstProxyValue(strings.TrimSpace(cfg.CookieName), "station_slot"),
		PublicHost:      strings.TrimSpace(cfg.PublicHost),
		AuthURL:         strings.TrimSpace(cfg.AuthURL),
		SessionURL:      strings.TrimSpace(cfg.SessionURL),
		SessionToken:    strings.TrimSpace(cfg.SessionToken),
		Protocol:        proxyProtocol,
	})
	if err := saveSlotRecord(rec); err != nil {
		die("save proxy config: %v", err)
	}

	self, err := os.Executable()
	if err != nil {
		die("resolve executable: %v", err)
	}
	daemon, err := startDetachedProcess(self, []string{proxyMagic, cfg.App})
	if err != nil {
		die("start proxy daemon: %v", err)
	}
	rec.PID = daemon
	if err := saveSlotRecord(rec); err != nil {
		die("save proxy pid: %v", err)
	}
	fmt.Printf("proxy started  app=%s  port=%d  active=%s  standby=%s  pid=%d\n", cfg.App, cfg.ProxyPort, rec.ActiveUpstream, rec.StandbyUpstream, daemon)
}

func cmdProxySwap(cfg proxyArgs) {
	unlock, lockErr := lockProxy(cfg.App)
	if lockErr != nil {
		die("%v", lockErr)
	}
	defer unlock()
	rec := loadSlotRecord(cfg.App)
	if rec == nil {
		die("no proxy running for app %q", cfg.App)
	}
	prev := *rec
	if strings.TrimSpace(cfg.ActiveUpstream) != "" {
		rec.ActiveUpstreams = nil
		rec.ActiveUpstream = strings.TrimSpace(cfg.ActiveUpstream)
	}
	if cfg.ClearStandby {
		rec.StandbyWeight = 0
		rec.StandbyUpstreams = nil
		rec.StandbyUpstream = ""
		rec.StandbySlot = ""
	} else if strings.TrimSpace(cfg.StandbyUpstream) != "" {
		rec.StandbyUpstreams = nil
		rec.StandbyUpstream = strings.TrimSpace(cfg.StandbyUpstream)
		rec.StandbySlot = firstProxyValue(normalizeProxySlot(cfg.StandbySlot), rec.StandbySlot, nextProxySlot(rec.ActiveSlot))
	}
	if slot := normalizeProxySlot(cfg.ActiveSlot); slot != "" {
		rec.ActiveSlot = slot
	}
	if slot := normalizeProxySlot(cfg.StandbySlot); slot != "" && !cfg.ClearStandby {
		rec.StandbySlot = slot
	}
	if mode := normalizeProxyTrafficMode(cfg.TrafficMode); mode != "" {
		rec.TrafficMode = mode
	}
	if cookie := strings.TrimSpace(cfg.CookieName); cookie != "" {
		rec.CookieName = cookie
	}
	if cfg.ClearPublicHost {
		rec.PublicHost = ""
	} else if cfg.PublicHost != "" {
		rec.PublicHost = strings.TrimSpace(cfg.PublicHost)
	}
	if cfg.AuthURL != "" {
		rec.AuthURL = strings.TrimSpace(cfg.AuthURL)
	}
	if cfg.SessionURL != "" {
		rec.SessionURL = strings.TrimSpace(cfg.SessionURL)
	}
	if cfg.SessionToken != "" {
		rec.SessionToken = strings.TrimSpace(cfg.SessionToken)
	}
	if runtime.GOOS == "linux" && rec.Journal == "" {
		die("proxy %q was started by an older version; restart it before switching", cfg.App)
	}
	if _, err := commitRoute(&prev, rec); err != nil {
		die("%v", err)
	}
	fmt.Printf("proxy %s updated  active=%s  standby=%s  traffic=%s  host=%s\n", cfg.App, rec.ActiveUpstream, rec.StandbyUpstream, rec.TrafficMode, rec.PublicHost)
}

func nextProxySlot(slot string) string {
	if normalizeProxySlot(slot) == "blue" {
		return "green"
	}
	return "blue"
}

func cmdProxyStop(app string) {
	unlock, lockErr := lockProxy(app)
	if lockErr != nil {
		die("%v", lockErr)
	}
	defer unlock()
	if err := stopProxy(app); err != nil {
		die("%v", err)
	}
	fmt.Printf("proxy %s stopped\n", app)
}

func stopProxy(app string) error {
	rec := loadSlotRecord(app)
	if rec == nil {
		return fmt.Errorf("no proxy config for app %q", app)
	}
	_ = os.RemoveAll(proxyDir(app))
	if rec.PID > 0 && pidAlive(rec.PID) {
		_ = killProcess(rec.PID)
	}
	return nil
}

func cmdProxyList() {
	recs := allSlotRecords()
	if len(recs) == 0 {
		fmt.Println("no proxies")
		return
	}
	sort.Slice(recs, func(i, j int) bool { return recs[i].App < recs[j].App })
	fmt.Printf("%-24s %-6s %-22s %-22s %-8s %-7s\n", "APP", "PORT", "ACTIVE", "STANDBY", "TRAFFIC", "PID")
	for _, rec := range recs {
		status := "stopped"
		if rec.PID > 0 && pidAlive(rec.PID) {
			status = fmt.Sprintf("%d", rec.PID)
		}
		fmt.Printf("%-24s %-6d %-22s %-22s %-8s %-7s\n", rec.App, rec.ProxyPort, rec.ActiveUpstream, rec.StandbyUpstream, rec.TrafficMode, status)
	}
}

func proxyControlPath(app string) string { return filepath.Join(proxyDir(app), "control.sock") }

// withControlSocket passes open a usable name for app's control socket. Unix
// socket paths are limited to about 107 bytes, which a long lane name in the
// default state directory exceeds. Linux then reaches the same file through an
// open descriptor of its directory.
func withControlSocket(app string, open func(path string) error) error {
	path := proxyControlPath(app)
	if len(path) <= 100 || runtime.GOOS != "linux" {
		return open(path)
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return open(fmt.Sprintf("/proc/self/fd/%d/%s", dir.Fd(), filepath.Base(path)))
}

func dialProxyControl(app string, timeout time.Duration) (c net.Conn, err error) {
	err = withControlSocket(app, func(path string) (err error) {
		c, err = net.DialTimeout("unix", path, timeout)
		return err
	})
	return c, err
}

// The private control socket carries a bounded record or a request to
// reload from disk. Acknowledgement follows immutable route publication.
func serveProxyControl(app string, reload func(uint64, *SlotRecord) bool) {
	path := proxyControlPath(app)
	_ = os.Remove(path)
	var l net.Listener
	err := withControlSocket(app, func(path string) (err error) {
		l, err = net.Listen("unix", path)
		return err
	})
	if err != nil {
		log.Printf("[proxy:%s] control socket unavailable (%v); using file watch only", app, err)
		return
	}
	_ = os.Chmod(path, 0o600)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(2 * time.Second))
				reader := bufio.NewReaderSize(c, 512)
				line, err := reader.ReadSlice('\n')
				if err != nil {
					return
				}
				msg := strings.TrimSpace(string(line))
				if msg == "reload" && reload(0, nil) {
					fmt.Fprintln(c, "ok")
					return
				}
				if raw, ok := strings.CutPrefix(msg, "stage "); ok {
					length, err := strconv.Atoi(raw)
					if err != nil || length <= 0 || length > 16<<10 {
						return
					}
					payload := make([]byte, length)
					if _, err = io.ReadFull(reader, payload); err != nil {
						return
					}
					var candidate SlotRecord
					valid := json.Unmarshal(payload, &candidate) == nil
					// The writer flushes the record to disk while this process
					// decodes it. Without the commit line nothing changes.
					if line, err = reader.ReadSlice('\n'); err != nil || string(line) != "commit\n" {
						return
					}
					if valid && reload(candidate.Generation, &candidate) {
						fmt.Fprintln(c, "ok", candidate.Generation, candidate.Journal)
						return
					}
				} else if raw, ok := strings.CutPrefix(msg, "apply "); ok {
					gen, err := strconv.ParseUint(raw, 10, 64)
					if err == nil && gen > 0 && reload(gen, nil) {
						fmt.Fprintln(c, "ok", gen)
						return
					}
				}
				fmt.Fprintln(c, "err")
			}(c)
		}
	}()
}

// notifyProxy makes the listener load the stored route and confirms that this
// exact generation is live. Repeating it is harmless.
func notifyProxy(rec *SlotRecord, timeout time.Duration) error {
	c, err := dialProxyControl(rec.App, timeout)
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(timeout))
	if _, err = fmt.Fprintln(c, "apply", rec.Generation); err != nil {
		return err
	}
	return expectReply(c, rec, fmt.Sprintf("ok %d\n", rec.Generation))
}

func expectReply(c net.Conn, rec *SlotRecord, want string) error {
	reply, err := bufio.NewReaderSize(c, 64).ReadSlice('\n')
	if err != nil {
		return err
	}
	if string(reply) != want {
		return fmt.Errorf("generation %d unconfirmed", rec.Generation)
	}
	return nil
}

// errRouteRestored reports a switch that was undone: the previous route is the
// stored one and the candidate can be discarded safely.
var errRouteRestored = errors.New("route activation unconfirmed; previous route restored")

type routeTiming struct{ Persist, Control time.Duration }

// commitRoute replaces prev by rec. It returns nil only once rec is durable and
// serving. On error the stored route is prev again, unless the error says
// otherwise: a failed route left on disk would be activated by the next
// reload, long after its containers are gone. The caller holds lockProxy.
func commitRoute(prev, rec *SlotRecord) (routeTiming, error) {
	var timing routeTiming
	rec = normalizeSlotRecord(rec)
	var conn net.Conn
	if rec.Journal != "" {
		var err error
		if conn, err = dialProxyControl(rec.App, time.Second); err != nil {
			return timing, fmt.Errorf("control connection failed, route unchanged: %w", err)
		}
		defer conn.Close()
		staged := *rec
		staged.Generation++
		data, err := json.Marshal(&staged)
		if err != nil {
			return timing, err
		}
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		if _, err = conn.Write(append(fmt.Appendf(nil, "stage %d\n", len(data)), data...)); err != nil {
			return timing, fmt.Errorf("stage route, route unchanged: %w", err)
		}
	}
	t := time.Now()
	err := saveRouteSwap(rec)
	timing.Persist = time.Since(t)
	if err != nil {
		return timing, fmt.Errorf("save proxy config, route unchanged: %w", err)
	}
	t = time.Now()
	err = errors.New("no staged route")
	if conn != nil {
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		if _, err = io.WriteString(conn, "commit\n"); err == nil {
			err = expectReply(conn, rec, fmt.Sprintf("ok %d %s\n", rec.Generation, rec.Journal))
		}
	}
	if err != nil {
		// A slow flush can outlive the control connection, and a reply can get
		// lost. The record is durable, so ask the listener to load it.
		err = notifyProxy(rec, time.Second)
	}
	timing.Control = time.Since(t)
	if err == nil {
		return timing, nil
	}
	restored := *prev
	restored.Generation = rec.Generation
	if saveErr := saveRouteSwap(&restored); saveErr != nil {
		return timing, fmt.Errorf("route stored but activation unconfirmed (%w), and the previous route could not be restored: %w", err, saveErr)
	}
	rec.Generation = restored.Generation
	if again := notifyProxy(&restored, time.Second); again != nil {
		return timing, fmt.Errorf("%w; listener not responding: %w", errRouteRestored, again)
	}
	return timing, fmt.Errorf("%w: %w", errRouteRestored, err)
}
