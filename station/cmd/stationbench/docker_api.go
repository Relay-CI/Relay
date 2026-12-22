package main

// docker-api engine: drives the Docker Engine REST API directly over its
// Unix socket, so no CLI process spawn is charged to Docker. Readiness is
// probed on the container's bridge IP from the engine host's network
// namespace — the same way Station is measured.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type dockerAPIEngine struct {
	hc    *http.Client
	image string
	lim   limits

	mu  sync.Mutex
	ids map[int]string // instance index → container ID (density memory reads)
}

func newDockerAPIEngine(sock, image string, lim limits) *dockerAPIEngine {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		},
		MaxIdleConnsPerHost: 8,
	}
	return &dockerAPIEngine{hc: &http.Client{Transport: tr}, image: image, lim: lim, ids: map[int]string{}}
}

func (e *dockerAPIEngine) name() string { return "docker" }

func (e *dockerAPIEngine) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := e.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

func dockerMemBytes(s string) int64 {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return 0
	}
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "g"):
		mult, s = 1<<30, strings.TrimSuffix(s, "g")
	case strings.HasSuffix(s, "m"):
		mult, s = 1<<20, strings.TrimSuffix(s, "m")
	case strings.HasSuffix(s, "k"):
		mult, s = 1<<10, strings.TrimSuffix(s, "k")
	}
	n, _ := strconv.ParseInt(s, 10, 64)
	return n * mult
}

func (e *dockerAPIEngine) start(ctx context.Context, i int, phases map[string]float64) (string, func() error, error) {
	hostCfg := map[string]any{"NetworkMode": "bridge"}
	if m := dockerMemBytes(e.lim.memory); m > 0 {
		hostCfg["Memory"] = m
		hostCfg["MemorySwap"] = m // like Station: no swap beyond the limit
	}
	if e.lim.cpus > 0 {
		hostCfg["NanoCpus"] = int64(e.lim.cpus * 1e9)
	}
	if e.lim.pids > 0 {
		hostCfg["PidsLimit"] = e.lim.pids
	}
	create := map[string]any{
		"Image":      e.image,
		"Env":        []string{"APP_VERSION=v1", "PORT=8080"},
		"HostConfig": hostCfg,
	}
	t0 := time.Now()
	var created struct{ Id string }
	if err := e.call(ctx, http.MethodPost, "/containers/create", create, &created); err != nil {
		return "", nil, err
	}
	id := created.Id
	e.mu.Lock()
	e.ids[i] = id
	e.mu.Unlock()
	stop := func() error {
		c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		started := time.Now()
		// Graceful stop then remove, like `docker stop && docker rm` (and
		// like Station's SIGTERM-then-cleanup stop).
		if err := e.call(c, http.MethodPost, "/containers/"+id+"/stop?t=5", nil, nil); err != nil && !strings.Contains(err.Error(), "304") {
			return err
		}
		phases["docker_stop"] = ms(time.Since(started))
		removal := time.Now()
		err := e.call(c, http.MethodDelete, "/containers/"+id+"?v=1", nil, nil)
		phases["docker_remove"] = ms(time.Since(removal))
		return err
	}
	t1 := time.Now()
	phases["docker_create"] = ms(t1.Sub(t0))
	if err := e.call(ctx, http.MethodPost, "/containers/"+id+"/start", nil, nil); err != nil {
		return "", stop, err
	}
	t2 := time.Now()
	phases["docker_start"] = ms(t2.Sub(t1))
	var insp struct {
		NetworkSettings struct {
			IPAddress string
			Networks  map[string]struct{ IPAddress string }
		}
	}
	if err := e.call(ctx, http.MethodGet, "/containers/"+id+"/json", nil, &insp); err != nil {
		return "", stop, err
	}
	phases["docker_inspect"] = ms(time.Since(t2))
	ip := insp.NetworkSettings.IPAddress
	if ip == "" {
		for _, n := range insp.NetworkSettings.Networks {
			ip = n.IPAddress
		}
	}
	if ip == "" {
		return "", stop, fmt.Errorf("container %s has no IP", id[:12])
	}
	return net.JoinHostPort(ip, "8080"), stop, nil
}
