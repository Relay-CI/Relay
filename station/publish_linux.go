//go:build linux

package main

// Pre-forwarded port publishing for Windows hosts.
//
// WSL2 makes a port bound inside the VM reachable from Windows only after
// its localhost relay notices the new listener, which took 160–990 ms in
// local measurements. A deploy that binds a fresh port per container pays
// that on every start. The daemon therefore keeps a small pool of loopback
// listeners open ahead of time; WSL has already forwarded them when a
// container needs one. Publishing a bridge container attaches a pool port
// to the container's IP:port, and the daemon relays each TCP connection
// (zero-copy splice between the two sockets on Linux), the role docker-proxy
// plays for Docker.
//
// Containers keep their own network namespace, unlike the host-network mode
// Relay used on Windows before.

import (
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type pubPort struct {
	port   int
	born   time.Time // when listening began; WSL forwards it some time later
	l      net.Listener
	target atomic.Pointer[string] // "ip:port" or nil when unassigned
}

type publishPool struct {
	mu     sync.Mutex
	bind   string
	want   int
	free   []*pubPort
	byPort map[int]*pubPort
}

var publisher = &publishPool{byPort: map[int]*pubPort{}}

// initPublishPool starts the pool. size 0 disables pre-warming; publishing
// still works, with a cold port per request.
func initPublishPool(size int) {
	publisher.mu.Lock()
	publisher.bind = strings.TrimSpace(os.Getenv("STATION_PUBLISH_BIND"))
	if publisher.bind == "" {
		publisher.bind = "127.0.0.1"
	}
	publisher.want = size
	publisher.mu.Unlock()
	go publisher.refill()
}

func publishPoolSize() int {
	if v := strings.TrimSpace(os.Getenv("STATION_PUBLISH_POOL")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return min(n, 256)
		}
	}
	return 8
}

func (p *publishPool) listen(port int) (*pubPort, error) {
	l, err := net.Listen("tcp", net.JoinHostPort(p.bind, strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	pp := &pubPort{port: l.Addr().(*net.TCPAddr).Port, l: l, born: time.Now()}
	go pp.serve()
	return pp, nil
}

func (p *publishPool) refill() {
	for {
		p.mu.Lock()
		need := p.want - len(p.free)
		p.mu.Unlock()
		if need <= 0 {
			return
		}
		pp, err := p.listen(0)
		if err != nil {
			daemonLog("publish pool: %v", err)
			return
		}
		p.mu.Lock()
		p.free = append(p.free, pp)
		p.byPort[pp.port] = pp
		p.mu.Unlock()
	}
}

// acquire attaches a port to target. want > 0 asks for that exact port
// (re-adoption after a daemon restart).
func (p *publishPool) acquire(target string, want int) (int, error) {
	p.mu.Lock()
	var pp *pubPort
	if want > 0 {
		if cur, ok := p.byPort[want]; ok {
			for i, f := range p.free {
				if f == cur {
					p.free = append(p.free[:i], p.free[i+1:]...)
					pp = cur
					break
				}
			}
			if pp == nil {
				p.mu.Unlock()
				return 0, fmt.Errorf("port %d is already published", want)
			}
		}
	} else if len(p.free) > 0 {
		// Oldest first: it has had the longest time to be forwarded.
		pp = p.free[0]
		p.free = p.free[1:]
	}
	p.mu.Unlock()
	if pp == nil {
		var err error
		if pp, err = p.listen(want); err != nil {
			return 0, fmt.Errorf("publish: %w", err)
		}
		p.mu.Lock()
		p.byPort[pp.port] = pp
		p.mu.Unlock()
	}
	pp.target.Store(&target)
	go p.refill()
	return pp.port, nil
}

// release detaches a port. New connections are refused at once; open ones
// finish. The listener returns to the pool, still forwarded by WSL.
func (p *publishPool) release(port int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pp, ok := p.byPort[port]
	if !ok || pp.target.Load() == nil {
		return
	}
	pp.target.Store(nil)
	// A returned port is already forwarded: keep it (behind older ports)
	// rather than a fresh one, up to twice the pool size.
	p.free = append(p.free, pp)
	if p.want == 0 || len(p.free) > 2*p.want {
		// Drop the youngest spare.
		youngest := 0
		for i, f := range p.free {
			if f.born.After(p.free[youngest].born) {
				youngest = i
			}
		}
		victim := p.free[youngest]
		p.free = append(p.free[:youngest], p.free[youngest+1:]...)
		delete(p.byPort, victim.port)
		_ = victim.l.Close()
	}
}

func (pp *pubPort) serve() {
	for {
		c, err := pp.l.Accept()
		if err != nil {
			return
		}
		t := pp.target.Load()
		if t == nil {
			_ = c.Close()
			continue
		}
		go relayTCP(c, *t)
	}
}

func relayTCP(client net.Conn, target string) {
	defer client.Close()
	up, err := net.DialTimeout("tcp", target, 3*time.Second)
	if err != nil {
		return
	}
	defer up.Close()
	done := make(chan struct{}, 2)
	pipe := func(dst, src net.Conn) {
		// *net.TCPConn → *net.TCPConn uses splice(2): no copy through user space.
		_, _ = io.Copy(dst, src)
		if cw, ok := dst.(*net.TCPConn); ok {
			_ = cw.CloseWrite()
		}
		done <- struct{}{}
	}
	go pipe(up, client)
	go pipe(client, up)
	<-done
	<-done
}
