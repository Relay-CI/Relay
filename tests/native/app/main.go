// Test helper for validate.py: a small app, a load generator and a client that
// holds long connections open. It has no dependencies, so it runs from scratch
// images.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "load":
			load(os.Args[2:])
			return
		case "hold":
			hold(os.Args[2:])
			return
		}
	}
	serve()
}

func redis(cmds ...string) (string, error) {
	u, err := url.Parse(os.Getenv("CACHE_URL"))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("no CACHE_URL")
	}
	c, err := net.DialTimeout("tcp", u.Host, 3*time.Second)
	if err != nil {
		return "", err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(3 * time.Second))
	if p, ok := u.User.Password(); ok {
		cmds = append([]string{"AUTH " + p}, cmds...)
	}
	r, last := bufio.NewReader(c), ""
	for _, cmd := range cmds {
		fmt.Fprintf(c, "%s\r\n", cmd)
		if last, err = r.ReadString('\n'); err != nil {
			return "", err
		}
		if last[0] == '-' {
			return "", fmt.Errorf("%s", strings.TrimSpace(last))
		}
		if last[0] == '$' && last[1] != '-' {
			last, _ = r.ReadString('\n')
		}
	}
	return strings.TrimSpace(strings.TrimPrefix(last, ":")), nil
}

var ballast [][]byte

func serve() {
	version, health := os.Getenv("VERSION"), os.Getenv("HEALTH")
	port := os.Getenv("PORT")
	if port == "" {
		port = "3000"
	}
	host, _ := os.Hostname()
	var ready atomic.Int64
	num := func(r *http.Request, name string) int { n, _ := strconv.Atoi(r.URL.Query().Get(name)); return n }
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if health != "" && r.URL.Path == health {
			ready.Add(1)
			return
		}
		var out string
		var err error
		switch r.URL.Path {
		case "/v":
			json.NewEncoder(w).Encode(map[string]any{"version": version, "port": port, "host": host, "ready": ready.Load()})
			return
		case "/set":
			out, err = redis("SET mark " + r.URL.Query().Get("v"))
		case "/get":
			out, err = redis("GET mark")
		case "/push": // acknowledged writes, counted by /len
			out, err = redis("RPUSH log " + r.URL.Query().Get("v"))
		case "/len":
			out, err = redis("LLEN log")
		case "/last":
			out, err = redis("LINDEX log -1")
		case "/dial": // can this container reach another one?
			var c net.Conn
			if c, err = net.DialTimeout("tcp", r.URL.Query().Get("addr"), 2*time.Second); err == nil {
				c.Close()
				out = "connected"
			}
		case "/burn": // CPU time received during a fixed wall time
			var wg sync.WaitGroup
			before, wall := cpuTime(), time.Duration(num(r, "ms"))*time.Millisecond
			for i := 0; i < 4; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for end := time.Now().Add(wall); time.Now().Before(end); {
					}
				}()
			}
			wg.Wait()
			out = strconv.FormatFloat((cpuTime()-before)/wall.Seconds(), 'f', 3, 64)
		case "/alloc":
			for i := 0; i < num(r, "mb"); i++ {
				b := make([]byte, 1<<20)
				for j := 0; j < len(b); j += 4096 {
					b[j] = 1
				}
				ballast = append(ballast, b)
			}
			out = "ok"
		case "/stream":
			for i := 0; i < num(r, "ticks"); i++ {
				if _, err := fmt.Fprintln(w, i); err != nil {
					return
				}
				w.(http.Flusher).Flush()
				time.Sleep(100 * time.Millisecond)
			}
			return
		case "/ws": // line echo over an upgraded connection
			c, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer c.Close()
			fmt.Fprint(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: echo\r\nConnection: Upgrade\r\n\r\n")
			rw.Flush()
			for {
				line, err := rw.ReadString('\n')
				if err != nil {
					return
				}
				rw.WriteString(line)
				rw.Flush()
			}
		default:
			http.NotFound(w, r)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		fmt.Fprint(w, out)
	})
	fmt.Println("listening", port, version)
	panic(http.ListenAndServe(":"+port, nil))
}

// cpuTime is this process's CPU use in seconds, from /proc/self/stat.
func cpuTime() float64 {
	b, _ := os.ReadFile("/proc/self/stat")
	f := strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+1:]))
	if len(f) < 13 {
		return 0
	}
	u, _ := strconv.ParseFloat(f[11], 64)
	s, _ := strconv.ParseFloat(f[12], 64)
	return (u + s) / 100
}

type badResponse struct {
	At    float64 `json:"at"`
	Code  int     `json:"code"`
	Error string  `json:"error,omitempty"`
}

// load sends requests over keep-alive connections until the time is up. Every
// response other than 200 is a failure.
func load(args []string) {
	fs := flag.NewFlagSet("load", flag.ExitOnError)
	target, clients, wall := fs.String("url", "", ""), fs.Int("c", 8, ""), fs.Duration("d", 10*time.Second, "")
	pause := fs.Duration("pause", 0, "wait between requests of one client")
	fs.Parse(args)
	client := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: *clients},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var mu sync.Mutex
	var latencies []float64
	var bad []badResponse
	codes := map[int]int{}
	failed := 0
	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < *clients; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var mine []float64
			for time.Since(start) < *wall {
				t, code, text := time.Now(), 0, ""
				resp, err := client.Get(*target)
				if err == nil {
					code = resp.StatusCode
					_, err = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
				if err != nil {
					text = err.Error()
				}
				if err == nil && code == 200 {
					mine = append(mine, float64(time.Since(t).Microseconds())/1000)
				}
				mu.Lock()
				codes[code]++
				if err != nil || code != 200 {
					failed++
					if len(bad) < 20 {
						bad = append(bad, badResponse{t.Sub(start).Seconds(), code, text})
					}
				}
				mu.Unlock()
				if err != nil {
					time.Sleep(5 * time.Millisecond)
				}
				time.Sleep(*pause)
			}
			mu.Lock()
			latencies = append(latencies, mine...)
			mu.Unlock()
		}()
	}
	wg.Wait()
	secs := time.Since(start).Seconds()
	sort.Float64s(latencies)
	at := func(q float64) float64 {
		if len(latencies) == 0 {
			return 0
		}
		return latencies[min(int(q*float64(len(latencies))), len(latencies)-1)]
	}
	json.NewEncoder(os.Stdout).Encode(map[string]any{"ok": len(latencies), "failed": failed, "codes": codes, "errors": bad,
		"rps": float64(len(latencies)) / secs, "p50_ms": at(.5), "p95_ms": at(.95), "p99_ms": at(.99), "max_ms": at(1)})
}

// hold keeps upgraded and streaming connections open and reports how many
// broke before the time was up.
func hold(args []string) {
	fs := flag.NewFlagSet("hold", flag.ExitOnError)
	addr, sockets, streams, wall := fs.String("addr", "", ""), fs.Int("ws", 4, ""), fs.Int("streams", 4, ""), fs.Duration("d", 10*time.Second, "")
	fs.Parse(args)
	var wg sync.WaitGroup
	var brokenWS, brokenStreams atomic.Int64
	start := time.Now()
	run := func(n int, broken *atomic.Int64, f func(net.Conn, *bufio.Reader) error) {
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c, err := net.DialTimeout("tcp", *addr, 3*time.Second)
				if err == nil {
					err = f(c, bufio.NewReader(c))
					c.Close()
				}
				if err != nil {
					broken.Add(1)
					fmt.Fprintf(os.Stderr, "%.2fs %v\n", time.Since(start).Seconds(), err)
				}
			}()
		}
	}
	run(*sockets, &brokenWS, func(c net.Conn, r *bufio.Reader) error {
		fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: test\r\nUpgrade: echo\r\nConnection: Upgrade\r\n\r\n")
		c.SetDeadline(time.Now().Add(5 * time.Second))
		resp, err := http.ReadResponse(r, nil)
		if err != nil || resp.StatusCode != 101 {
			return fmt.Errorf("upgrade: %v %v", resp, err)
		}
		for i := 0; time.Since(start) < *wall; i++ {
			c.SetDeadline(time.Now().Add(3 * time.Second))
			fmt.Fprintf(c, "%d\n", i)
			if line, err := r.ReadString('\n'); err != nil || line != fmt.Sprintf("%d\n", i) {
				return fmt.Errorf("echo %d: %q %v", i, line, err)
			}
			time.Sleep(100 * time.Millisecond)
		}
		return nil
	})
	ticks := int(wall.Seconds() * 10)
	run(*streams, &brokenStreams, func(c net.Conn, r *bufio.Reader) error {
		fmt.Fprintf(c, "GET /stream?ticks=%d HTTP/1.1\r\nHost: test\r\nConnection: close\r\n\r\n", ticks)
		resp, err := http.ReadResponse(r, nil)
		if err != nil || resp.StatusCode != 200 {
			return fmt.Errorf("stream: %v %v", resp, err)
		}
		body := bufio.NewScanner(resp.Body)
		n := 0
		for body.Scan() {
			n++
		}
		if n != ticks || body.Err() != nil {
			return fmt.Errorf("stream ended after %d of %d: %v", n, ticks, body.Err())
		}
		return nil
	})
	wg.Wait()
	json.NewEncoder(os.Stdout).Encode(map[string]any{"ws": *sockets, "ws_broken": brokenWS.Load(), "streams": *streams, "streams_broken": brokenStreams.Load()})
}
