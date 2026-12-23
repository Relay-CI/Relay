package main

import (
	"io"
	"net"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestProxyReplicaPools(t *testing.T) {
	rec := &SlotRecord{ActiveSlot: "blue", StandbySlot: "green", ActiveUpstream: "a", ActiveUpstreams: []string{"a", "b"}, StandbyUpstream: "c", StandbyUpstreams: []string{"c", "d"}}
	seen := map[string]int{}
	for i := 0; i < 8; i++ {
		for _, slot := range []string{"blue", "green"} {
			target := proxyTargetForRequest(rec, httptest.NewRequest("GET", "/?__relay_target="+slot, nil))
			if target.Slot != slot {
				t.Fatal(target)
			}
			seen[target.Upstream]++
		}
	}
	for _, name := range []string{"a", "b", "c", "d"} {
		if seen[name] != 4 {
			t.Fatal(seen)
		}
	}
}

func TestProxyTCPGenerationDrain(t *testing.T) {
	listen := func() net.Listener {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		return l
	}
	app := func(id string) string {
		l := listen()
		go func() {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(5 * time.Second))
			io.WriteString(conn, id)
			body, _ := io.ReadAll(conn)
			io.WriteString(conn, id+string(body))
		}()
		return l.Addr().String()
	}
	var current atomic.Pointer[SlotRecord]
	current.Store(&SlotRecord{ActiveUpstream: app("a")})
	l := listen()
	go serveStationTCP(l, current.Load)
	dial := func(want string) *net.TCPConn {
		c, err := net.DialTimeout("tcp", l.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		c.SetDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, 1)
		if _, err := io.ReadFull(c, buf); err != nil || string(buf) != want {
			t.Fatal(err, string(buf))
		}
		return c.(*net.TCPConn)
	}
	old := dial("a")
	current.Store(&SlotRecord{ActiveUpstream: app("b")})
	fresh := dial("b")
	for c, id := range map[*net.TCPConn]string{old: "a", fresh: "b"} {
		io.WriteString(c, "body")
		c.CloseWrite()
		body, err := io.ReadAll(c)
		if err != nil || string(body) != id+"body" {
			t.Fatal(err, string(body))
		}
	}
}

func TestLiveProxyRouteGeneration(t *testing.T) {
	old := prepareProxyRoute(&SlotRecord{TrafficMode: "session", PublicHost: "App.Example:443", SessionURL: "http://old:8080/edge?app=a", SessionToken: "old"})
	next := prepareProxyRoute(&SlotRecord{TrafficMode: "session", SessionURL: "http://new:8080/edge?app=b", SessionToken: "new"})
	if old.publicHost != "app.example" || old.session.Host != "old:8080" || old.session.RawQuery != "app=a" || old.SessionToken != "old" || next.session.Host != "new:8080" || next.SessionToken != "new" {
		t.Fatal("route generation mixed session details")
	}
	if prepareProxyRoute(&SlotRecord{TrafficMode: "edge", SessionURL: old.SessionURL}).session != nil {
		t.Fatal("edge route retained a session endpoint")
	}
}
