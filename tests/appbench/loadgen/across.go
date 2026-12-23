package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/webrtc/v4"
	"golang.org/x/crypto/bcrypt"
)

const benchPassword = "bench-password-1"

// cmdSeed prints SQL with fixed content. Run it once and load the same file everywhere.
func cmdSeed(args []string) {
	f := flag.NewFlagSet("seed", flag.ExitOnError)
	n := f.Int("users", 2000, "")
	f.Parse(args)
	hash, err := bcrypt.GenerateFromPassword([]byte(benchPassword), bcrypt.DefaultCost) // the cost Across uses
	if err != nil {
		fatal("%v", err)
	}
	fmt.Printf(`BEGIN;
CREATE TEMP TABLE u AS SELECT i, 'bu'||lpad(i::text,5,'0') AS name FROM generate_series(1,%[1]d) i;
INSERT INTO accounts SELECT name, 'Bench '||i, convert_to('%[2]s','UTF8') FROM u;
INSERT INTO sessions SELECT sha256(convert_to('bench-token-'||i,'UTF8')), name, '2099-01-01' FROM u;
CREATE TEMP TABLE p AS SELECT a.i, k, a.name AS a, b.name AS b, 'd:'||least(a.name,b.name)||':'||greatest(a.name,b.name) AS id
  FROM u a CROSS JOIN generate_series(1,5) k JOIN u b ON b.i=(a.i+k-1)%%%[1]d+1;
INSERT INTO relations SELECT a, b, false FROM p;
INSERT INTO conversations SELECT id, 'direct', '', a, '2026-01-01', timestamptz '2026-01-01'+k*interval '1 minute' FROM p;
INSERT INTO conversation_members SELECT id, x, '2026-01-01', '2026-01-01', '2026-01-01' FROM p CROSS JOIN LATERAL (VALUES (a),(b)) v(x);
INSERT INTO messages SELECT 'seed-'||i||'-'||k||'-'||m, id, CASE WHEN m%%2=0 THEN a ELSE b END, 'text', 'Synthetic message '||m||' '||repeat('x',60), NULL,
  timestamptz '2026-01-01'+m*interval '1 second' FROM p CROSS JOIN generate_series(1,20) m;
INSERT INTO call_history SELECT 'seed-'||i||'-'||k, a, b, 'call.end', '2026-01-01', '2026-01-01' FROM p;
COMMIT;
VACUUM ANALYZE;
`, *n, hash)
}

type event struct {
	V    int             `json:"v"`
	Type string          `json:"type"`
	Call string          `json:"call,omitempty"`
	To   string          `json:"to,omitempty"`
	From string          `json:"from,omitempty"`
	Data json.RawMessage `json:"data,omitempty"`
}

type peer struct {
	name string
	conn *websocket.Conn
	in   chan event
	gone chan struct{}
}

// dial opens and authenticates one socket. It returns the upgrade time and the time until "ready".
func (t *target) dial(i int) (*peer, float64, float64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	began := time.Now()
	c, _, err := websocket.Dial(ctx, strings.Replace(t.base, "http", "ws", 1)+"/v1/ws", &websocket.DialOptions{HTTPClient: t.client(1), Host: t.host})
	if err != nil {
		return nil, 0, 0, err
	}
	up := since(began)
	c.SetReadLimit(200000)
	p := &peer{user(i), c, make(chan event, 512), make(chan struct{})}
	token, _ := json.Marshal(map[string]string{"Token": bearer(i)})
	if err = c.Write(ctx, websocket.MessageText, token); err != nil {
		return nil, 0, 0, err
	}
	go func() {
		defer close(p.gone)
		for {
			_, b, err := c.Read(context.Background())
			if err != nil {
				return
			}
			var e event
			if json.Unmarshal(b, &e) == nil {
				select {
				case p.in <- e:
				default:
				}
			}
		}
	}()
	if _, err = p.wait("ready"); err != nil {
		c.CloseNow()
		return nil, 0, 0, err
	}
	return p, up, since(began), nil
}

func (p *peer) send(e event) error {
	e.V = 1
	b, _ := json.Marshal(e)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return p.conn.Write(ctx, websocket.MessageText, b)
}

func (p *peer) wait(kind string) (event, error) {
	limit := time.After(10 * time.Second)
	for {
		select {
		case e := <-p.in:
			if e.Type == kind {
				return e, nil
			}
			if e.Type == "call.busy" || e.Type == "call.unavailable" {
				return e, fmt.Errorf("%s while waiting for %s", e.Type, kind)
			}
		case <-p.gone:
			return event{}, fmt.Errorf("socket closed while waiting for %s", kind)
		case <-limit:
			return event{}, fmt.Errorf("timeout waiting for %s", kind)
		}
	}
}

func (p *peer) drain() {
	for len(p.in) > 0 {
		<-p.in
	}
}

// connect rings b from a and returns the call after b accepted, with the ring and accept times.
func connect(a, b *peer) (id string, ring, accept float64, err error) {
	a.drain()
	b.drain()
	began := time.Now()
	if err = a.send(event{Type: "call.invite", To: b.name}); err != nil {
		return
	}
	e, err := b.wait("call.invite")
	if err != nil {
		return
	}
	ring, id = since(began), e.Call
	if err = b.send(event{Type: "call.accept", Call: id}); err != nil {
		return
	}
	_, err = a.wait("call.accept")
	return id, ring, since(began), err
}

func hangup(a, b *peer, id string) error {
	if err := a.send(event{Type: "call.end", Call: id}); err != nil {
		return err
	}
	if _, err := a.wait("call.end"); err != nil {
		return err
	}
	_, err := b.wait("call.end")
	return err
}

type tally struct {
	sync.Mutex
	v      map[string][]float64
	errs   map[string]int
	failed int
}

func newTally() *tally { return &tally{v: map[string][]float64{}, errs: map[string]int{}} }
func (t *tally) add(k string, x float64) {
	t.Lock()
	t.v[k] = append(t.v[k], x)
	t.Unlock()
}
func (t *tally) fail(err error) {
	t.Lock()
	t.failed++
	s := err.Error()
	t.errs[s[max(0, len(s)-100):]]++
	t.Unlock()
}
func (t *tally) report(extra map[string]any) {
	for k, v := range t.v {
		extra[k] = summarize(v)
	}
	extra["failed"], extra["errors"] = t.failed, t.errs
	emit(extra)
}

// pairs dials 2n users, 16 at a time, and hands back the complete pairs.
func (t *target) pairs(first, n int, r *tally) [][2]*peer {
	out := make([][2]*peer, n)
	var wg sync.WaitGroup
	slots := make(chan struct{}, 16)
	for i := range 2 * n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			p, up, ready, err := t.dial(first + i)
			if err != nil {
				r.fail(err)
				return
			}
			r.add("connect", up)
			r.add("ready", ready)
			out[i/2][i%2] = p
		}()
	}
	wg.Wait()
	var whole [][2]*peer
	for _, p := range out {
		if p[0] != nil && p[1] != nil {
			whole = append(whole, p)
		}
	}
	return whole
}

func shut(pairs [][2]*peer) {
	for _, p := range pairs {
		p[0].conn.CloseNow()
		p[1].conn.CloseNow()
	}
}

// cmdWS measures connection setup, protocol pings and an application round trip
// (a to app to b to app to a) at a fixed message rate below the app's own limit.
func cmdWS(args []string) {
	f := flag.NewFlagSet("ws", flag.ExitOnError)
	var t target
	t.flags(f)
	n, dur, rate := f.Int("pairs", 25, ""), f.Duration("d", 4*time.Second, ""), f.Float64("rate", 20, "round trips/s per pair")
	first := f.Int("first", 1, "first synthetic user")
	f.Parse(args)
	r := newTally()
	pairs := t.pairs(*first, *n, r)
	var wg sync.WaitGroup
	for k, p := range pairs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, b := p[0], p[1]
			id, _, _, err := connect(a, b)
			if err != nil {
				r.fail(err)
				return
			}
			stop := make(chan struct{})
			go func() {
				for {
					select {
					case e := <-b.in:
						if e.Type == "call.track.update" {
							b.send(event{Type: e.Type, Call: id, Data: e.Data})
						}
					case <-stop:
						return
					}
				}
			}()
			gap := time.Duration(1e9 / *rate)
			time.Sleep(gap * time.Duration(k) / time.Duration(len(pairs)))
			end := time.Now().Add(*dur)
			for i := 0; time.Now().Before(end); i++ {
				began := time.Now()
				if err = a.send(event{Type: "call.track.update", Call: id, Data: json.RawMessage(`{"front":true,"rear":false}`)}); err == nil {
					_, err = a.wait("call.track.update")
				}
				if err != nil {
					r.fail(err)
					break
				}
				r.add("message_rtt", since(began))
				if i%10 == 0 {
					began = time.Now()
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					err = a.conn.Ping(ctx)
					cancel()
					if err != nil {
						r.fail(err)
						break
					}
					r.add("ping_rtt", since(began))
				}
				time.Sleep(gap - time.Since(began))
			}
			close(stop)
			hangup(a, b, id)
		}()
	}
	wg.Wait()
	shut(pairs)
	r.report(map[string]any{"pairs": len(pairs)})
}

// cmdCall places complete calls. With -rtc two real WebRTC peers negotiate over
// the app's signalling; their ICE and DTLS packets go straight between them.
func cmdCall(args []string) {
	f := flag.NewFlagSet("call", flag.ExitOnError)
	var t target
	t.flags(f)
	n, dur, rtc := f.Int("pairs", 10, ""), f.Duration("d", 4*time.Second, ""), f.Bool("rtc", false, "")
	first, rate := f.Int("first", 1, "first synthetic user"), f.Float64("rate", 8, "most calls/s per pair; Across allows 100 messages/s per socket")
	f.Parse(args)
	r := newTally()
	pairs := t.pairs(*first, *n, r)
	began := time.Now()
	var wg sync.WaitGroup
	for _, p := range pairs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Since(began) < *dur {
				next := time.Now().Add(time.Duration(1e9 / *rate))
				if err := place(p[0], p[1], *rtc, r); err != nil {
					r.fail(err)
					return
				}
				time.Sleep(time.Until(next))
			}
		}()
	}
	wg.Wait()
	secs := time.Since(began).Seconds()
	shut(pairs)
	r.report(map[string]any{"pairs": len(pairs), "calls_per_second": round(float64(len(r.v["negotiated"])) / secs)})
}

func place(a, b *peer, rtc bool, r *tally) error {
	began := time.Now()
	id, ring, accept, err := connect(a, b)
	if err != nil {
		return err
	}
	ended := false
	defer func() {
		// Across keeps a call open when a socket drops, and both users stay busy.
		if !ended {
			a.send(event{Type: "call.end", Call: id})
		}
	}()
	sdp := "v=0\r\n" + strings.Repeat("a=synthetic:0123456789\r\n", 120) // about the size of a two-video offer
	if !rtc {
		body, _ := json.Marshal(map[string]string{"sdp": sdp})
		ice := json.RawMessage(`{"candidate":"candidate:1 1 udp 2130706431 192.0.2.1 50000 typ host","sdpMid":"0","sdpMLineIndex":0}`)
		if err = a.send(event{Type: "call.offer", Call: id, Data: body}); err != nil {
			return err
		}
		if _, err = b.wait("call.offer"); err != nil {
			return err
		}
		if err = b.send(event{Type: "call.answer", Call: id, Data: body}); err != nil {
			return err
		}
		for range 5 {
			if err = b.send(event{Type: "call.ice", Call: id, Data: ice}); err != nil {
				return err
			}
		}
		for _, k := range []string{"call.answer", "call.ice", "call.ice", "call.ice", "call.ice", "call.ice"} {
			if _, err = a.wait(k); err != nil {
				return err
			}
		}
	} else if err = negotiate(a, b, id); err != nil {
		return err
	}
	r.add("ring", ring)
	r.add("accepted", accept)
	r.add("negotiated", since(began))
	ended = true
	return hangup(a, b, id)
}

func negotiate(a, b *peer, id string) error {
	var s webrtc.SettingEngine
	s.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	s.SetIncludeLoopbackCandidate(true)
	s.SetInterfaceFilter(func(n string) bool { return n == "lo" })
	api := webrtc.NewAPI(webrtc.WithSettingEngine(s))
	failed, up := make(chan error, 8), make(chan struct{}, 2)
	make1 := func(p *peer) (*webrtc.PeerConnection, error) {
		pc, err := api.NewPeerConnection(webrtc.Configuration{}) // no STUN or TURN server
		if err != nil {
			return nil, err
		}
		pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
			if st == webrtc.PeerConnectionStateConnected {
				up <- struct{}{}
			} else if st == webrtc.PeerConnectionStateFailed {
				select {
				case failed <- fmt.Errorf("peer connection failed"):
				default:
				}
			}
		})
		return pc, nil
	}
	pa, err := make1(a)
	if err != nil {
		return err
	}
	defer pa.Close()
	pb, err := make1(b)
	if err != nil {
		return err
	}
	defer pb.Close()
	trickle := func(p *peer) func(*webrtc.ICECandidate) {
		return func(c *webrtc.ICECandidate) {
			if c != nil {
				d, _ := json.Marshal(c.ToJSON())
				p.send(event{Type: "call.ice", Call: id, Data: d})
			}
		}
	}
	if _, err = pa.CreateDataChannel("bench", nil); err != nil {
		return err
	}
	offer, err := pa.CreateOffer(nil)
	if err != nil {
		return err
	}
	send := func(p *peer, kind, sdp string) error {
		d, _ := json.Marshal(map[string]string{"sdp": sdp})
		return p.send(event{Type: kind, Call: id, Data: d})
	}
	// The description goes first, so candidates never overtake it.
	if err = send(a, "call.offer", offer.SDP); err != nil {
		return err
	}
	pa.OnICECandidate(trickle(a))
	if err = pa.SetLocalDescription(offer); err != nil {
		return err
	}
	got, err := b.wait("call.offer")
	if err != nil {
		return err
	}
	var d struct{ SDP string }
	json.Unmarshal(got.Data, &d)
	if err = pb.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: d.SDP}); err != nil {
		return err
	}
	answer, err := pb.CreateAnswer(nil)
	if err != nil {
		return err
	}
	if err = send(b, "call.answer", answer.SDP); err != nil {
		return err
	}
	pb.OnICECandidate(trickle(b))
	if err = pb.SetLocalDescription(answer); err != nil {
		return err
	}
	ready, limit := 0, time.After(15*time.Second)
	add := func(pc *webrtc.PeerConnection, e event) error {
		if e.Type == "call.answer" {
			var d struct{ SDP string }
			json.Unmarshal(e.Data, &d)
			return pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: d.SDP})
		}
		if e.Type != "call.ice" {
			return nil
		}
		var c webrtc.ICECandidateInit
		if err := json.Unmarshal(e.Data, &c); err != nil {
			return err
		}
		return pc.AddICECandidate(c)
	}
	for ready < 2 {
		select {
		case <-up:
			ready++
		case err = <-failed:
			return err
		case e := <-a.in:
			err = add(pa, e)
		case e := <-b.in:
			err = add(pb, e)
		case <-limit:
			return fmt.Errorf("timeout connecting WebRTC peers")
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// cmdHold opens idle sockets step by step. After each step it prints a line and
// waits for one on stdin, so the caller can measure the server in between.
func cmdHold(args []string) {
	f := flag.NewFlagSet("hold", flag.ExitOnError)
	var t target
	t.flags(f)
	steps := f.String("steps", "100,500,1000", "")
	f.Parse(args)
	in := bufio.NewScanner(os.Stdin)
	var open []*peer
	next := 1
	for _, s := range strings.Split(*steps, ",") {
		var want int
		fmt.Sscan(s, &want)
		r := newTally()
		var mu sync.Mutex
		var wg sync.WaitGroup
		slots := make(chan struct{}, 32)
		began := time.Now()
		for ; next <= want; next++ {
			wg.Add(1)
			slots <- struct{}{}
			go func(i int) {
				defer wg.Done()
				defer func() { <-slots }()
				p, _, ready, err := t.dial(i)
				if err != nil {
					r.fail(err)
					return
				}
				r.add("ready", ready)
				mu.Lock()
				open = append(open, p)
				mu.Unlock()
			}(next)
		}
		wg.Wait()
		secs := time.Since(began).Seconds()
		time.Sleep(time.Second)
		alive := 0
		for _, p := range open {
			select {
			case <-p.gone:
			default:
				alive++
			}
		}
		r.report(map[string]any{"wanted": want, "open": alive, "connects_per_second": round(float64(len(r.v["ready"])) / secs)})
		if !in.Scan() {
			break
		}
	}
	for _, p := range open {
		p.conn.CloseNow()
	}
}
