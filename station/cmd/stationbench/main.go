// Command stationbench measures container startup, readiness, traffic
// switching and teardown for Station and comparable runtimes.
//
// It deliberately uses only the standard library and talks to runtimes the
// same way Relay does: Station through its daemon API, Docker and Podman
// through their CLIs, crun/runc through an OCI bundle. Every sample is kept so
// distributions can be recomputed later.
//
// Timers use time.Now() deltas, which Go backs with CLOCK_MONOTONIC.
package main

import (
	"bufio"
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type sample struct {
	Engine    string             `json:"engine"`
	Scenario  string             `json:"scenario"`
	Iteration int                `json:"iteration"`
	OK        bool               `json:"ok"`
	Error     string             `json:"error,omitempty"`
	PhasesMS  map[string]float64 `json:"phases_ms"`
	TotalMS   float64            `json:"total_ms"`
}

type summary struct {
	Engine      string  `json:"engine"`
	Scenario    string  `json:"scenario"`
	Metric      string  `json:"metric"`
	N           int     `json:"n"`
	FailureRate float64 `json:"failure_rate"`
	Failures    int     `json:"failures"`
	Min         float64 `json:"min"`
	Max         float64 `json:"max"`
	Mean        float64 `json:"mean"`
	Median      float64 `json:"median"`
	P90         float64 `json:"p90"`
	P95         float64 `json:"p95"`
	P99         float64 `json:"p99"`
	P999        float64 `json:"p999,omitempty"`
	StdDev      float64 `json:"stddev"`
	CI95Low     float64 `json:"ci95_low"`
	CI95High    float64 `json:"ci95_high"`
}

const loadWorkers = 4

type report struct {
	Started  time.Time         `json:"started"`
	Host     map[string]string `json:"host"`
	Config   map[string]any    `json:"config"`
	Samples  []sample          `json:"samples"`
	Summary  []summary         `json:"summary"`
	Extra    []summary         `json:"extra,omitempty"` // aggregates not backed by per-sample rows
	Warnings []string          `json:"warnings,omitempty"`
}

type engine interface {
	name() string
	// start launches one instance and returns where to probe it plus a stop func.
	start(ctx context.Context, i int, phases map[string]float64) (target string, stop func() error, err error)
}

var runID = fmt.Sprintf("%x", randomID())

func randomID() [12]byte {
	var b [12]byte
	if _, err := crand.Read(b[:]); err != nil {
		panic(err)
	}
	return b
}

type benchmarkFailure string

func main() {
	defer func() {
		if v := recover(); v != nil {
			if m, ok := v.(benchmarkFailure); ok {
				fmt.Fprintln(os.Stderr, "stationbench:", m)
				os.Exit(1)
			}
			panic(v)
		}
	}()
	var (
		compare    = flag.String("compare", "station", "comma-separated engines: station,docker,podman,crun,runc")
		iterations = flag.Int("iterations", 100, "measured iterations per engine")
		warmup     = flag.Int("warmup", 3, "unmeasured warmup iterations per engine")
		image      = flag.String("image", "relay-bench", "Station snapshot / Docker image name")
		daemon     = flag.String("daemon", "unix:/run/station/station.sock", "Station daemon address: unix:/path or tcp:PORT")
		tokenFile  = flag.String("token-file", "", "file holding the Station daemon bearer token (TCP only)")
		dockerCmd  = flag.String("docker", "docker", "docker CLI command (may include args, e.g. \"wsl -d docker-desktop docker\")")
		bundle     = flag.String("bundle", "", "OCI bundle directory for crun/runc")
		ociBin     = flag.String("oci-bin", "", "path to crun/runc binary (default: look up engine name)")
		body       = flag.String("expect", "", "substring the HTTP response body must contain (default: any 2xx)")
		path       = flag.String("path", "/", "HTTP readiness path")
		probeEvery = flag.Duration("probe-interval", 500*time.Microsecond, "delay between readiness probes")
		timeout    = flag.Duration("timeout", 30*time.Second, "per-iteration readiness timeout")
		out        = flag.String("out", "", "write JSON report to this file (CSV written alongside)")
		netMode    = flag.String("net", "", "Station net mode: \"\" (default), bridge, host")
		seed       = flag.Int64("seed", time.Now().UnixNano(), "seed for interleaving order")
		scenario   = flag.String("scenario", "fresh-start", "fresh-start | swap (Station proxy switch)")
		nativeBin  = flag.String("native-bin", "", "binary for the unisolated 'native' diagnostic engine")
		dockerSock = flag.String("docker-socket", "/var/run/docker.sock", "Docker Engine API socket for the docker-api engine")
		memLimit   = flag.String("memory", "", "memory limit applied to every engine (e.g. 512m)")
		cpuLimit   = flag.Float64("cpus", 0, "CPU limit applied to every engine")
		pidsLimit  = flag.Int("pids", 0, "pids limit applied to every engine")
		dockerImg  = flag.String("docker-image", "", "image for docker/podman/docker-api (default: --image)")
		publish    = flag.Bool("publish", false, "Station: relay a pre-forwarded loopback port to each bridge container and probe it (Windows client path)")
		count      = flag.Int("count", 100, "density: containers to run at once")
		parallel   = flag.Int("parallel", 16, "density: concurrent start requests")
	)
	flag.Parse()
	if *iterations < 1 || *warmup < 0 || *count < 1 || *count > 1000 || *parallel < 1 || *parallel > 64 || *timeout <= 0 {
		fatal("invalid benchmark bounds")
	}
	switch *scenario {
	case "swap":
		if *compare != "station" {
			fatal("swap is Station only")
		}
	case "density":
		if strings.Contains(*compare, "crun") || strings.Contains(*compare, "runc") {
			fatal("cannot share writable OCI bundles")
		}
	case "fresh-start":
	default:
		fatal("unknown scenario %s", *scenario)
	}

	rep := &report{Started: time.Now().UTC(), Host: hostInfo(), Config: map[string]any{
		"compare": *compare, "iterations": *iterations, "warmup": *warmup, "image": *image,
		"probe_interval": probeEvery.String(), "timeout": timeout.String(), "path": *path,
		"expect": *body, "net": *netMode, "seed": *seed, "scenario": *scenario,
		"memory": *memLimit, "cpus": *cpuLimit, "pids": *pidsLimit,
	}}
	lim := limits{memory: *memLimit, cpus: *cpuLimit, pids: *pidsLimit}
	if *dockerImg == "" {
		*dockerImg = *image
	}

	var engines []engine
	for _, name := range strings.Split(*compare, ",") {
		name = strings.TrimSpace(name)
		switch name {
		case "":
		case "station":
			c, err := newDaemonClient(*daemon, *tokenFile)
			if err != nil {
				fatal("station: %v", err)
			}
			engines = append(engines, &stationEngine{c: c, image: *image, net: *netMode, lim: lim, publish: *publish})
		case "docker-api":
			engines = append(engines, newDockerAPIEngine(*dockerSock, *dockerImg, lim))
		case "docker", "podman":
			cmd := *dockerCmd
			if name == "podman" && cmd == "docker" {
				cmd = "podman"
			}
			engines = append(engines, &cliEngine{label: name, argv: strings.Fields(cmd), image: *dockerImg, lim: lim})
		case "native":
			// Diagnostic only: the same binary with no isolation at all.
			engines = append(engines, &nativeEngine{bin: *nativeBin})
		case "crun", "runc":
			bin := *ociBin
			if bin == "" {
				bin = name
			}
			if *bundle == "" {
				fatal("%s requires --bundle", name)
			}
			engines = append(engines, &ociEngine{label: name, bin: bin, bundle: *bundle})
		default:
			fatal("unknown engine %q", name)
		}
	}
	if len(engines) == 0 {
		fatal("no engines selected")
	}

	prober := &prober{path: *path, expect: *body, every: *probeEvery}
	rng := rand.New(rand.NewSource(*seed))

	if *scenario == "density" {
		for _, e := range engines {
			runDensity(rep, e, *count, *parallel, *timeout, prober)
		}
		rep.Config["count"], rep.Config["parallel"] = *count, *parallel
	} else if *scenario == "swap" {
		c, err := newDaemonClient(*daemon, *tokenFile)
		if err != nil {
			fatal("station: %v", err)
		}
		runSwap(rep, c, *image, lim, *netMode, *iterations, *warmup, *timeout, prober)
	} else {
		total := *warmup + *iterations
		for i := 0; i < total; i++ {
			order := rng.Perm(len(engines)) // alternate engine order every round
			for _, idx := range order {
				e := engines[idx]
				s := runOnce(e, i, *timeout, prober)
				if i >= *warmup || !s.OK {
					if i < *warmup {
						s.Scenario += "-warmup"
					}
					s.Iteration = i - *warmup
					rep.Samples = append(rep.Samples, s)
				}
				if !s.OK {
					fmt.Fprintf(os.Stderr, "%s #%d: %s\n", e.name(), i, s.Error)
				}
			}
		}
	}

	rep.Summary = append(summarize(rep.Samples), rep.Extra...)
	printSummary(os.Stdout, rep.Summary)
	if *out != "" {
		writeReport(*out, rep)
	}
	for _, row := range rep.Summary {
		if row.Failures > 0 {
			fatal("failures recorded, see report")
		}
	}
}

func runOnce(e engine, i int, timeout time.Duration, p *prober) sample {
	s := sample{Engine: e.name(), Scenario: "fresh-start", PhasesMS: map[string]float64{}}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	t0 := time.Now()
	target, stop, err := e.start(ctx, i, s.PhasesMS)
	if err != nil {
		s.TotalMS = ms(time.Since(t0))
		s.Error = err.Error()
		if stop != nil {
			if cleanupErr := stop(); cleanupErr != nil {
				s.Error += "; cleanup: " + cleanupErr.Error()
			}
		}
		return s
	}
	tStarted := time.Now()
	probes, err := p.wait(ctx, target)
	tReady := time.Now()
	s.PhasesMS["start_call"] = ms(tStarted.Sub(t0))
	s.PhasesMS["readiness_wait"] = ms(tReady.Sub(tStarted))
	s.PhasesMS["probes"] = float64(probes)
	s.TotalMS = ms(tReady.Sub(t0))
	if err != nil {
		s.Error = "readiness: " + err.Error()
	} else {
		s.OK = true
	}
	tStop := time.Now()
	if stopErr := stop(); stopErr != nil {
		s.OK = false
		s.Error = strings.TrimSpace(s.Error + " stop: " + stopErr.Error())
	}
	s.PhasesMS["stop"] = ms(time.Since(tStop))
	return s
}

// ─── readiness probing ───────────────────────────────────────────────────────

type prober struct {
	path   string
	expect string
	every  time.Duration
}

func (p *prober) wait(ctx context.Context, target string) (int, error) {
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext:       (&net.Dialer{Timeout: 50 * time.Millisecond}).DialContext,
	}, Timeout: 2 * time.Second}
	url := "http://" + target + p.path
	n := 0
	for {
		n++
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		resp, err := client.Do(req)
		if err == nil {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
			resp.Body.Close()
			if resp.StatusCode/100 == 2 && (p.expect == "" || bytes.Contains(b, []byte(p.expect))) {
				return n, nil
			}
		}
		select {
		case <-ctx.Done():
			if err == nil {
				err = ctx.Err()
			}
			return n, err
		case <-time.After(p.every):
		}
	}
}

// ─── Station daemon client ───────────────────────────────────────────────────

type serverTiming map[string]float64
type daemonClient struct {
	base  string
	token string
	http  *http.Client
}

func newDaemonClient(addr, tokenFile string) (*daemonClient, error) {
	c := &daemonClient{}
	tr := &http.Transport{MaxIdleConnsPerHost: 4}
	switch {
	case strings.HasPrefix(addr, "unix:"):
		sock := strings.TrimPrefix(addr, "unix:")
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}
		c.base = "http://station"
	case strings.HasPrefix(addr, "tcp:"):
		c.base = "http://127.0.0.1:" + strings.TrimPrefix(addr, "tcp:")
	default:
		return nil, fmt.Errorf("daemon address must start with unix: or tcp:")
	}
	if tokenFile != "" {
		b, err := os.ReadFile(tokenFile)
		if err != nil {
			return nil, err
		}
		c.token = strings.TrimSpace(string(b))
	}
	c.http = &http.Client{Transport: tr, Timeout: 60 * time.Second}
	return c, nil
}

func (c *daemonClient) do(ctx context.Context, method, path string, in, out any) error {
	var rd io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if timing, ok := out.(serverTiming); ok {
		for _, part := range strings.Split(resp.Header.Get("Server-Timing"), ",") {
			key, v, ok := strings.Cut(strings.TrimSpace(part), ";dur=")
			if value, err := strconv.ParseFloat(v, 64); ok && err == nil {
				timing["daemon_"+key] = value
			}
		}
		out = nil
	}
	b, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return readErr
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: %d %s", method, path, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

type runResp struct {
	ID       string             `json:"id"`
	PID      int                `json:"pid"`
	Port     int                `json:"port"`
	IP       string             `json:"ip"`
	HostPort int                `json:"host_port,omitempty"`
	PhasesUS map[string]float64 `json:"phases_us,omitempty"`
}

type stationEngine struct {
	c       *daemonClient
	image   string
	net     string
	lim     limits
	publish bool
}

// limits are applied identically to every engine so the work is equivalent.
type limits struct {
	memory string
	cpus   float64
	pids   int
}

func (lim limits) apply(req map[string]any) {
	if lim.memory != "" {
		req["memory"] = lim.memory
	}
	if lim.cpus > 0 {
		req["cpus"] = strconv.FormatFloat(lim.cpus, 'f', -1, 64)
	}
	if lim.pids > 0 {
		req["pids_limit"] = lim.pids
	}
}

func (e *stationEngine) name() string { return "station" }

func (e *stationEngine) start(ctx context.Context, i int, phases map[string]float64) (string, func() error, error) {
	app := fmt.Sprintf("bench-%s-%d", runID, i)
	var r runResp
	req := map[string]any{"app": app, "image": e.image, "net_mode": e.net, "env": []string{"APP_VERSION=v1", "PORT=8080"}, "port": 8080}
	if e.net == "host" {
		// Shared host network: the daemon allocates a free port and sets
		// PORT, as relayd's Windows path does.
		req["env"] = []string{"APP_VERSION=v1"}
		delete(req, "port")
	}
	e.lim.apply(req)
	if e.publish {
		req["publish"] = true
	}
	err := e.c.do(ctx, http.MethodPost, "/container/run", req, &r)
	stop := func() error {
		return e.c.do(context.Background(), http.MethodPost, "/container/stop", map[string]any{"app": app}, nil)
	}
	if err != nil {
		return "", stop, err
	}
	for k, v := range r.PhasesUS {
		phases["daemon_"+k] = v / 1000
	}
	if r.HostPort > 0 {
		return net.JoinHostPort("127.0.0.1", strconv.Itoa(r.HostPort)), stop, nil
	}
	host := r.IP
	if host == "" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, strconv.Itoa(r.Port)), stop, nil
}

// ─── swap scenario: atomic route switch through a persistent proxy ──────────

func runSwap(rep *report, c *daemonClient, image string, lim limits, netMode string, iterations, warmup int, timeout time.Duration, p *prober) {
	ctx := context.Background()
	app := fmt.Sprintf("benchswap-%s", runID)
	start := func(slot string) (runResp, error) {
		var r runResp
		req := map[string]any{"app": app + "-" + slot, "image": image, "net_mode": netMode, "env": []string{"SLOT=" + slot, "APP_VERSION=v1"}}
		lim.apply(req)
		err := c.do(ctx, http.MethodPost, "/container/run", req, &r)
		return r, err
	}
	blue, err := start("blue")
	if err != nil {
		fatal("swap: start blue: %v", err)
	}
	cleanup := func(path, name string) {
		if err := c.do(ctx, http.MethodPost, path, map[string]any{"app": name}, nil); err != nil {
			rep.Samples = append(rep.Samples, sample{Engine: "station", Scenario: "swap-cleanup", Error: err.Error()})
		}
	}
	defer cleanup("/container/stop", app+"-blue")
	green, err := start("green")
	if err != nil {
		fatal("swap: start green: %v", err)
	}

	defer cleanup("/container/stop", app+"-green")
	up := func(r runResp) string {
		h := r.IP
		if h == "" {
			h = "127.0.0.1"
		}
		return net.JoinHostPort(h, strconv.Itoa(r.Port))
	}
	for _, r := range []runResp{blue, green} {
		tctx, cancel := context.WithTimeout(ctx, timeout)
		_, err := p.wait(tctx, up(r))
		cancel()
		if err != nil {
			fatal("swap: upstream not ready: %v", err)
		}
	}
	var ps struct {
		Port int `json:"port"`
	}
	if err := c.do(ctx, http.MethodPost, "/proxy/start", map[string]any{"app": app, "active_upstream": up(blue), "active_slot": "blue"}, &ps); err != nil {
		fatal("swap: proxy start: %v", err)
	}
	defer cleanup("/proxy/stop", app)
	proxyAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(ps.Port))
	tctx, cancel := context.WithTimeout(ctx, timeout)
	if _, err := p.wait(tctx, proxyAddr); err != nil {
		cancel()
		fatal("swap: proxy not ready: %v", err)
	}
	cancel()

	// Continuous traffic during every swap: keep-alive clients that count
	// failed requests (any error or non-2xx is downtime) and record latency.
	stopLoad := make(chan struct{})
	var loadWG sync.WaitGroup
	var loadMu sync.Mutex
	var loadLat []float64
	var loadErrs, loadReqs int
	for w := 0; w < loadWorkers; w++ {
		loadWG.Add(1)
		go func() {
			defer loadWG.Done()
			lc := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1}, Timeout: 2 * time.Second}
			var lat []float64
			errs, reqs := 0, 0
			for {
				select {
				case <-stopLoad:
					loadMu.Lock()
					loadLat = append(loadLat, lat...)
					loadErrs += errs
					loadReqs += reqs
					loadMu.Unlock()
					return
				default:
				}
				t := time.Now()
				resp, err := lc.Get("http://" + proxyAddr + "/")
				reqs++
				if err != nil {
					errs++
					continue
				}
				_, readErr := io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if readErr != nil || resp.StatusCode/100 != 2 {
					errs++
					continue
				}
				lat = append(lat, ms(time.Since(t)))
			}
		}()
	}

	// A fresh connection per probe, so a probe can never ride a connection
	// the proxy opened before the switch.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 2 * time.Second}
	slotOf := func() string {
		resp, err := client.Get("http://" + proxyAddr + "/")
		if err != nil {
			return ""
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		slot := resp.Header.Get("X-Relay-Target")
		if readErr != nil || resp.StatusCode != 200 || !strings.Contains(string(body), "slot="+slot) {
			return ""
		}
		return slot
	}
	cur := "blue"
	for i := 0; i < warmup+iterations; i++ {
		next, nextUp := "green", up(green)
		if cur == "green" {
			next, nextUp = "blue", up(blue)
		}
		s := sample{Engine: "station", Scenario: "swap", PhasesMS: map[string]float64{}}
		t0 := time.Now()
		err := c.do(ctx, http.MethodPost, "/proxy/swap", map[string]any{"app": app, "active_upstream": nextUp, "active_slot": next}, serverTiming(s.PhasesMS))
		tAck := time.Now()
		s.PhasesMS["swap_rpc"] = ms(tAck.Sub(t0))
		if err == nil {
			// Time from the acknowledgement until the issue time of the first
			// request that was routed to the new slot. 0 means the switch was
			// already live for the very first request sent after the ack.
			deadline := tAck.Add(timeout)
			seen := false
			first := true
			for time.Now().Before(deadline) {
				tReq := time.Now()
				got := slotOf()
				if first {
					s.PhasesMS["probe_rtt"] = ms(time.Since(tReq))
					if got == next {
						s.PhasesMS["first_request_new_slot"] = 1
					} else {
						s.PhasesMS["first_request_new_slot"] = 0
					}
					first = false
				}
				if got == next {
					s.PhasesMS["visible_after_ack"] = ms(tReq.Sub(tAck))
					s.PhasesMS["confirmed_http"] = ms(time.Since(t0))
					seen = true
					break
				}
			}
			if seen && s.PhasesMS["first_request_new_slot"] != 1 {
				err = errors.New("first probe missed acknowledged generation")
			}
			if !seen {
				err = errors.New("proxy never served the new slot")
			}
		}
		s.TotalMS = ms(tAck.Sub(t0)) + s.PhasesMS["visible_after_ack"]
		if err != nil {
			s.Error = err.Error()
		} else {
			s.OK = true
		}
		cur = next
		if i >= warmup || !s.OK {
			if i < warmup {
				s.Scenario += "-warmup"
			}
			s.Iteration = i - warmup
			rep.Samples = append(rep.Samples, s)
		}
	}
	close(stopLoad)
	loadWG.Wait()
	rep.Config["load_workers"] = loadWorkers
	rep.Config["load_requests"] = loadReqs
	rep.Config["load_failed_requests"] = loadErrs
	sort.Float64s(loadLat)
	rep.Extra = append(rep.Extra, stats("station", "swap-under-load", "proxied_request_latency", loadLat, loadErrs))
}

// ─── Docker / Podman through their CLI ───────────────────────────────────────

type cliEngine struct {
	label string
	argv  []string
	image string
	lim   limits
}

func (e *cliEngine) name() string { return e.label }

func (e *cliEngine) start(ctx context.Context, i int, phases map[string]float64) (string, func() error, error) {
	port, err := freePort()
	if err != nil {
		return "", nil, err
	}
	name := fmt.Sprintf("stationbench-%s-%d", runID, i)
	args := append(append([]string{}, e.argv[1:]...), "run", "-d", "--rm", "--name", name,
		"-e", "PORT=8080", "-p", fmt.Sprintf("127.0.0.1:%d:8080", port))
	if e.lim.memory != "" {
		args = append(args, "--memory", e.lim.memory, "--memory-swap", e.lim.memory)
	}
	if e.lim.cpus > 0 {
		args = append(args, "--cpus", strconv.FormatFloat(e.lim.cpus, 'f', -1, 64))
	}
	if e.lim.pids > 0 {
		args = append(args, "--pids-limit", strconv.Itoa(e.lim.pids))
	}
	args = append(args, e.image)
	t0 := time.Now()
	out, err := exec.CommandContext(ctx, e.argv[0], args...).CombinedOutput()
	phases["cli_run"] = ms(time.Since(t0))
	stop := func() error {
		rm := append(append([]string{}, e.argv[1:]...), "rm", "-f", name)
		return exec.Command(e.argv[0], rm...).Run()
	}
	if err != nil {
		return "", nil, fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), stop, nil
}

// ─── native: unisolated process (latency-budget diagnostic, not a runtime) ──

type nativeEngine struct{ bin string }

func (e *nativeEngine) name() string { return "native-unisolated" }

func (e *nativeEngine) start(ctx context.Context, i int, phases map[string]float64) (string, func() error, error) {
	port, err := freePort()
	if err != nil {
		return "", nil, err
	}
	cmd := exec.Command(e.bin)
	cmd.Env = []string{fmt.Sprintf("PORT=%d", port), "APP_VERSION=v1"}
	t0 := time.Now()
	if err := cmd.Start(); err != nil {
		return "", nil, err
	}
	phases["fork_exec"] = ms(time.Since(t0))
	stop := func() error {
		_ = cmd.Process.Signal(os.Interrupt)
		_, _ = cmd.Process.Wait()
		return nil
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), stop, nil
}

// ─── crun / runc with an OCI bundle (host network namespace) ────────────────

type ociEngine struct {
	label  string
	bin    string
	bundle string
}

func (e *ociEngine) name() string { return e.label }

func (e *ociEngine) start(ctx context.Context, i int, phases map[string]float64) (string, func() error, error) {
	port, err := freePort()
	if err != nil {
		return "", nil, err
	}
	// The bundle's config.json reads PORT from the process env; rewrite it per run.
	cfgPath := filepath.Join(e.bundle, "config.json")
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return "", nil, err
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return "", nil, err
	}
	proc := cfg["process"].(map[string]any)
	env := []any{"PATH=/usr/bin:/bin", "APP_VERSION=v1", fmt.Sprintf("PORT=%d", port)}
	proc["env"] = env
	b, _ := json.MarshalIndent(cfg, "", " ")
	if err := os.WriteFile(cfgPath, b, 0644); err != nil {
		return "", nil, err
	}
	id := fmt.Sprintf("sb-%s-%d", runID, i)
	t0 := time.Now()
	cmd := exec.CommandContext(ctx, e.bin, "run", "-d", "--bundle", e.bundle, id)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	err = cmd.Run()
	phases["oci_run"] = ms(time.Since(t0))
	stop := func() error {
		_ = exec.Command(e.bin, "kill", id, "KILL").Run()
		for k := 0; k < 200; k++ {
			if exec.Command(e.bin, "delete", id).Run() == nil {
				return nil
			}
			time.Sleep(2 * time.Millisecond)
		}
		return exec.Command(e.bin, "delete", "-f", id).Run()
	}
	if err != nil {
		return "", stop, err
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), stop, nil
}

// ─── statistics and output ───────────────────────────────────────────────────

func summarize(samples []sample) []summary {
	type key struct{ e, s, m string }
	vals := map[key][]float64{}
	fails := map[key]int{}
	var order []key
	add := func(k key, v float64) {
		if _, ok := vals[k]; !ok {
			order = append(order, k)
		}
		vals[k] = append(vals[k], v)
	}
	for _, s := range samples {
		kt := key{s.Engine, s.Scenario, "total"}
		if !s.OK {
			if _, ok := vals[kt]; !ok {
				order = append(order, kt)
				vals[kt] = nil
			}
			fails[kt]++
			continue
		}
		add(kt, s.TotalMS)
		names := make([]string, 0, len(s.PhasesMS))
		for n := range s.PhasesMS {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			add(key{s.Engine, s.Scenario, n}, s.PhasesMS[n])
		}
	}
	var out []summary
	for _, k := range order {
		out = append(out, stats(k.e, k.s, k.m, vals[k], fails[k]))
	}
	return out
}

func stats(e, s, m string, v []float64, fails int) summary {
	r := summary{Engine: e, Scenario: s, Metric: m, N: len(v), Failures: fails}
	if len(v)+fails > 0 {
		r.FailureRate = float64(fails) / float64(len(v)+fails)
	}
	if len(v) == 0 {
		return r
	}
	sort.Float64s(v)
	sum := 0.0
	for _, x := range v {
		sum += x
	}
	r.Min, r.Max, r.Mean = v[0], v[len(v)-1], sum/float64(len(v))
	r.Median, r.P90, r.P95, r.P99 = pct(v, 50), pct(v, 90), pct(v, 95), pct(v, 99)
	if len(v) >= 1000 {
		r.P999 = pct(v, 99.9)
	}
	if len(v) > 1 {
		ss := 0.0
		for _, x := range v {
			ss += (x - r.Mean) * (x - r.Mean)
		}
		r.StdDev = math.Sqrt(ss / float64(len(v)-1))
		half := 1.96 * r.StdDev / math.Sqrt(float64(len(v)))
		r.CI95Low, r.CI95High = r.Mean-half, r.Mean+half
	}
	return r
}

func pct(sorted []float64, p float64) float64 {
	if len(sorted) == 1 {
		return sorted[0]
	}
	rank := p / 100 * float64(len(sorted)-1)
	lo := int(math.Floor(rank))
	hi := int(math.Ceil(rank))
	return sorted[lo] + (sorted[hi]-sorted[lo])*(rank-float64(lo))
}

func printSummary(w io.Writer, rows []summary) {
	bw := bufio.NewWriter(w)
	defer bw.Flush()
	fmt.Fprintf(bw, "%-8s %-11s %-22s %5s %4s %9s %9s %9s %9s %9s %9s\n", "engine", "scenario", "metric (ms)", "n", "fail", "min", "median", "mean", "p95", "p99", "max")
	for _, r := range rows {
		fmt.Fprintf(bw, "%-8s %-11s %-22s %5d %4d %9.3f %9.3f %9.3f %9.3f %9.3f %9.3f\n", r.Engine, r.Scenario, r.Metric, r.N, r.Failures, r.Min, r.Median, r.Mean, r.P95, r.P99, r.Max)
	}
}

func writeReport(path string, rep *report) {
	b, _ := json.MarshalIndent(rep, "", "  ")
	if err := os.WriteFile(path, b, 0644); err != nil {
		fatal("write report: %v", err)
	}
	f, err := os.Create(strings.TrimSuffix(path, filepath.Ext(path)) + ".csv")
	if err != nil {
		fatal("write csv: %v", err)
	}
	defer f.Close()
	cw := csv.NewWriter(f)
	_ = cw.Write([]string{"engine", "scenario", "iteration", "ok", "total_ms", "phase", "phase_ms", "error"})
	for _, s := range rep.Samples {
		if len(s.PhasesMS) == 0 {
			_ = cw.Write([]string{s.Engine, s.Scenario, strconv.Itoa(s.Iteration), strconv.FormatBool(s.OK), fmt.Sprintf("%.4f", s.TotalMS), "", "", s.Error})
		}
		for n, v := range s.PhasesMS {
			_ = cw.Write([]string{s.Engine, s.Scenario, strconv.Itoa(s.Iteration), strconv.FormatBool(s.OK), fmt.Sprintf("%.4f", s.TotalMS), n, fmt.Sprintf("%.4f", v), s.Error})
		}
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		fatal("write csv: %v", err)
	}
}

func hostInfo() map[string]string {
	h := map[string]string{"goos": runtime.GOOS, "goarch": runtime.GOARCH, "cpus": strconv.Itoa(runtime.NumCPU()), "go": runtime.Version()}
	if b, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		h["kernel"] = strings.TrimSpace(string(b))
	}
	if b, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "model name") {
				h["cpu"] = strings.TrimSpace(strings.SplitN(line, ":", 2)[1])
				break
			}
		}
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		h["meminfo"] = strings.SplitN(string(b), "\n", 2)[0]
	}
	if out, err := exec.Command("git", "rev-parse", "HEAD").Output(); err == nil {
		h["git_commit"] = strings.TrimSpace(string(out))
	}
	return h
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func ms(d time.Duration) float64 { return float64(d.Nanoseconds()) / 1e6 }

func fatal(format string, args ...any) {
	panic(benchmarkFailure(fmt.Sprintf(format, args...)))
}
