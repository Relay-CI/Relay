// Command loadgen drives one HTTP application and prints one JSON object per run.
//
//	loadgen http ...    closed loop, or open loop with -rate (latency from the intended start)
//	loadgen seed ...    SQL for a synthetic Across database
//	loadgen ws|call|hold ...   Across WebSocket, signalling and capacity scenarios
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// target is how every scenario reaches the application.
type target struct {
	base, connect, host string
	forwarded           bool // a fresh X-Forwarded-For per request, only for direct tests
}

func (t *target) flags(f *flag.FlagSet) {
	f.StringVar(&t.base, "base", "", "base URL, e.g. http://10.0.0.2:8080")
	f.StringVar(&t.connect, "connect", "", "dial this address instead of the URL's")
	f.StringVar(&t.host, "host", "", "Host header")
	f.BoolVar(&t.forwarded, "xff", false, "random X-Forwarded-For per request")
}

func (t *target) client(conns int) *http.Client {
	d := &net.Dialer{Timeout: 10 * time.Second}
	return &http.Client{Timeout: 60 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			MaxIdleConns: conns, MaxIdleConnsPerHost: conns, DisableCompression: true,
			// The certificate comes from the sandbox's own private authority.
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: t.host},
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if t.connect != "" {
					addr = t.connect
				}
				return d.DialContext(ctx, network, addr)
			}}}
}

type dist struct {
	N    int     `json:"n"`
	Avg  float64 `json:"avg"`
	P50  float64 `json:"p50"`
	P95  float64 `json:"p95"`
	P99  float64 `json:"p99"`
	Max  float64 `json:"max"`
	Rstd float64 `json:"stddev"`
}

func summarize(v []float64) dist {
	if len(v) == 0 {
		return dist{}
	}
	sort.Float64s(v)
	at := func(p float64) float64 { return round(v[max(0, int(math.Ceil(p*float64(len(v))))-1)]) }
	sum, sq := 0.0, 0.0
	for _, x := range v {
		sum += x
	}
	avg := sum / float64(len(v))
	for _, x := range v {
		sq += (x - avg) * (x - avg)
	}
	return dist{len(v), round(avg), at(.5), at(.95), at(.99), at(1), round(math.Sqrt(sq / float64(len(v))))}
}

func round(x float64) float64       { return math.Round(x*1000) / 1000 }
func ms(d time.Duration) float64    { return float64(d) / 1e6 }
func since(t time.Time) float64     { return ms(time.Since(t)) }
func user(i int) string             { return fmt.Sprintf("bu%05d", i) }
func bearer(i int) string           { return "bench-token-" + strconv.Itoa(i) }
func emit(v any)                    { json.NewEncoder(os.Stdout).Encode(v) }
func fatal(format string, a ...any) { fmt.Fprintf(os.Stderr, format+"\n", a...); os.Exit(1) }

// fill replaces {user} {peer} {token} {n} in URLs and bodies.
func fill(s string, i, users, n int) string {
	if !strings.Contains(s, "{") {
		return s
	}
	peer := i%users + 1
	a, b := user(i), user(peer)
	if a > b {
		a, b = b, a
	}
	return strings.NewReplacer("{user}", user(i), "{peer}", user(peer), "{conv}", "d:"+a+":"+b, "{n}", strconv.Itoa(n)).Replace(s)
}

func cmdHTTP(args []string) {
	f := flag.NewFlagSet("http", flag.ExitOnError)
	var t target
	t.flags(f)
	path, method, body := f.String("path", "/", ""), f.String("method", "GET", ""), f.String("body", "", "")
	auth := f.Bool("auth", false, "send the synthetic user's bearer token")
	conc, users := f.Int("c", 1, "connections"), f.Int("users", 2000, "seeded users")
	dur, warm := f.Duration("d", 3*time.Second, ""), f.Duration("warm", 500*time.Millisecond, "discarded")
	rate := f.Float64("rate", 0, "requests/s in total; 0 is a closed loop")
	want := f.Int("expect", 200, "expected status")
	f.Parse(args)

	type worker struct {
		lat, ttfb []float64
		bytes     int64
		status    map[int]int
		errs      map[string]int
	}
	workers := make([]worker, *conc)
	client := t.client(*conc)
	start := time.Now()
	from, end := start.Add(*warm), start.Add(*warm+*dur)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			me := &workers[w]
			me.status, me.errs = map[int]int{}, map[string]int{}
			cookies := map[string]string{} // like a browser: one affinity cookie per client
			buf := make([]byte, 64<<10)
			var gap time.Duration
			next := start
			if *rate > 0 {
				gap = time.Duration(float64(*conc) / *rate * 1e9)
				next = start.Add(gap * time.Duration(w) / time.Duration(*conc))
			}
			for n := 0; ; n++ {
				u := (w+n**conc)%*users + 1
				if len(cookies) > 0 {
					u = w%*users + 1
				}
				began := time.Now()
				if *rate > 0 {
					time.Sleep(time.Until(next))
					began, next = next, next.Add(gap)
				}
				if !began.Before(end) || !time.Now().Before(end.Add(5*time.Second)) {
					return
				}
				var first time.Time
				ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{GotFirstResponseByte: func() { first = time.Now() }})
				var rd io.Reader
				if *body != "" {
					rd = strings.NewReader(fill(*body, u, *users, n))
				}
				req, err := http.NewRequestWithContext(ctx, *method, t.base+fill(*path, u, *users, n), rd)
				if err != nil {
					fatal("%v", err)
				}
				req.Host = t.host
				if *auth {
					req.Header.Set("Authorization", "Bearer "+bearer(u))
				}
				if t.forwarded {
					req.Header.Set("X-Forwarded-For", fmt.Sprintf("10.%d.%d.%d", rand.IntN(256), rand.IntN(256), 1+rand.IntN(254)))
				}
				for k, v := range cookies {
					req.AddCookie(&http.Cookie{Name: k, Value: v})
				}
				resp, err := client.Do(req)
				var got int64
				if err == nil {
					for _, c := range resp.Cookies() {
						cookies[c.Name] = c.Value
					}
					got, err = io.CopyBuffer(struct{ io.Writer }{io.Discard}, resp.Body, buf)
					resp.Body.Close()
				}
				done := time.Now()
				if began.Before(from) {
					continue
				}
				if err != nil {
					me.errs[classify(err)]++
					continue
				}
				me.status[resp.StatusCode]++
				me.bytes += got
				if resp.StatusCode == *want && !done.After(end.Add(5*time.Second)) {
					me.lat = append(me.lat, ms(done.Sub(began)))
					me.ttfb = append(me.ttfb, ms(first.Sub(began)))
				}
			}
		}()
	}
	wg.Wait()
	secs := time.Since(from).Seconds()
	var lat, ttfb []float64
	var bytes int64
	status, errs := map[string]int{}, map[string]int{}
	failed := 0
	for _, w := range workers {
		lat, ttfb, bytes = append(lat, w.lat...), append(ttfb, w.ttfb...), bytes+w.bytes
		for k, v := range w.status {
			status[strconv.Itoa(k)] += v
			if k != *want {
				failed += v
			}
		}
		for k, v := range w.errs {
			errs[k] += v
			failed += v
		}
	}
	emit(map[string]any{"ok": len(lat), "failed": failed, "seconds": round(secs), "rps": round(float64(len(lat)) / secs), "mbps": round(float64(bytes) * 8 / 1e6 / secs),
		"latency": summarize(lat), "ttfb": summarize(ttfb), "status": status, "errors": errs})
}

func classify(err error) string {
	s := err.Error()
	for _, k := range []string{"Client.Timeout", "i/o timeout", "connection refused", "connection reset", "cannot assign requested address", "EOF"} {
		if strings.Contains(s, k) {
			return k
		}
	}
	return s[max(0, len(s)-80):]
}

func main() {
	if len(os.Args) < 2 {
		fatal("http, seed, ws, call or hold")
	}
	cmd := map[string]func([]string){"http": cmdHTTP, "seed": cmdSeed, "ws": cmdWS, "call": cmdCall, "hold": cmdHold}[os.Args[1]]
	if cmd == nil {
		fatal("unknown command %s", os.Args[1])
	}
	cmd(os.Args[2:])
}
