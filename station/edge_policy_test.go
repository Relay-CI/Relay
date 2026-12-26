package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEdgePolicyFailsClosed(t *testing.T) {
	answer := 204
	relayd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(answer) }))
	url := relayd.URL
	check := func(cfg *SlotRecord, want int) {
		t.Helper()
		r := httptest.NewRequest("GET", "/", nil)
		if got, _, _ := authorizeEdgeRequest(cfg, r); got != want {
			t.Fatalf("%+v: got %d, want %d", cfg, got, want)
		}
	}
	login := &SlotRecord{AccessPolicy: "relay-login", AuthURL: url}
	old := &SlotRecord{AuthURL: url} // written before policies were stored
	check(login, 204)
	answer = 401
	check(login, 401)
	answer = 500
	check(login, 503)
	relayd.Close()
	check(login, 503)
	check(old, 503)
	check(&SlotRecord{AccessPolicy: "relay-login"}, 503)
	check(&SlotRecord{AccessPolicy: "something-new"}, 503)
	check(&SlotRecord{AccessPolicy: "public", AuthURL: url}, 204)
	check(&SlotRecord{AccessPolicy: "ip-allowlist", AuthURL: url}, 403)
	check(&SlotRecord{AccessPolicy: "ip-allowlist", IPAllowlist: "192.0.2.0/24"}, 204) // httptest's peer
}

func TestEdgeClientIPIgnoresVisitorHeaders(t *testing.T) {
	ip := func(trust bool, peer, forwarded string) string {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = net.JoinHostPort(peer, "1234")
		r.Header.Set("X-Forwarded-For", forwarded)
		r.Header.Set("X-Real-Ip", "203.0.113.7")
		return edgeClientIP(&SlotRecord{TrustForwarded: trust}, r).String()
	}
	for _, c := range []struct {
		trust                 bool
		peer, forwarded, want string
	}{
		{false, "127.0.0.1", "203.0.113.7", "127.0.0.1"},
		{true, "198.51.100.1", "203.0.113.7", "198.51.100.1"},
		{true, "127.0.0.1", "203.0.113.7, 198.51.100.2", "198.51.100.2"},
		{true, "127.0.0.1", "garbage", "<nil>"},
	} {
		if got := ip(c.trust, c.peer, c.forwarded); got != c.want {
			t.Fatalf("%+v: %s", c, got)
		}
	}
}

func TestSessionTrafficBypassesAMissingRelayd(t *testing.T) {
	slot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, "%s %s %d [%s]", r.Method, r.URL.RequestURI(), len(b), r.Header.Get("X-Relay-Edge-Token"))
	}))
	defer slot.Close()
	cut := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	defer cut.Close()
	gone := httptest.NewServer(nil)
	gone.Close()
	send := func(relayd, method, uri, body string) (int, string) {
		cfg := &SlotRecord{TrafficMode: "session", SessionURL: relayd}
		ctx := context.WithValue(context.Background(), routeContextKey{}, prepareProxyRoute(cfg))
		ctx = context.WithValue(ctx, proxyTargetKey{}, proxyTargetMeta{Slot: "blue", Upstream: strings.TrimPrefix(slot.URL, "http://")})
		req, _ := http.NewRequestWithContext(ctx, method, relayd, io.NopCloser(strings.NewReader(body)))
		req.Header.Set("X-Relay-Original-Uri", uri)
		req.Header.Set("X-Relay-Edge-Token", "secret")
		resp, err := sessionTransport{http.DefaultTransport}.RoundTrip(req)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	big := strings.Repeat("x", 1<<20)
	if c, b := send(gone.URL, "POST", "/a%20b?c=1", big); c != 200 || b != "POST /a%20b?c=1 1048576 []" {
		t.Fatal(c, b)
	}
	if c, _ := send(gone.URL, "POST", relayPresencePath, "tab"); c != 204 {
		t.Fatal("heartbeat reached the app")
	}
	if c, b := send(cut.URL, "GET", "/", ""); c != 200 {
		t.Fatal(c, b)
	}
	if c, _ := send(cut.URL, "POST", "/", "pay"); c != 0 {
		t.Fatal("repeated a write that relayd may have delivered")
	}
}

func TestCookieSlot(t *testing.T) {
	for value, want := range map[string]string{"blue": "blue", "abc-_1.green": "green", "abc": "", "": "", "x.red": ""} {
		if got := cookieSlot(value); got != want {
			t.Fatalf("%q: %q", value, got)
		}
	}
}
