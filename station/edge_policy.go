package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Access policies the listener decides by itself, so these lanes keep serving
// while relayd is down. Every other policy needs relayd for each request and
// is refused when it cannot answer.
const (
	edgePolicyPublic      = "public"
	edgePolicyIPAllowlist = "ip-allowlist"
)

// proxyProtocol is raised when a listener must be replaced to enforce what the
// daemon stores. Version 2 decides access policies itself.
const proxyProtocol = 2

const (
	relayPresencePath       = "/__relay/presence"
	relayPresenceScriptPath = "/__relay/presence.js"
)

// authorizeEdgeRequest applies the lane's access policy. The returned header
// carries cookies relayd wants the visitor to keep.
func authorizeEdgeRequest(cfg *SlotRecord, r *http.Request) (int, string, http.Header) {
	switch cfg.AccessPolicy {
	case edgePolicyPublic:
		return http.StatusNoContent, "", nil
	case edgePolicyIPAllowlist:
		if ipInAllowlist(cfg.IPAllowlist, edgeClientIP(cfg, r)) {
			return http.StatusNoContent, "", nil
		}
		return http.StatusForbidden, "request blocked", nil
	case "":
		// Written by an older relayd: it decides, and no URL means no policy.
	default:
		if cfg.AuthURL == "" {
			return http.StatusServiceUnavailable, "access check unavailable", nil
		}
	}
	return proxyAuthorizeRequest(cfg, r)
}

// edgeClientIP is the address an access decision may rely on. A forwarded
// address counts only when a proxy on this machine added it.
func edgeClientIP(cfg *SlotRecord, r *http.Request) net.IP {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer := net.ParseIP(host)
	if peer == nil || !cfg.TrustForwarded || !localProxyPeer(peer) {
		return peer
	}
	values := r.Header.Values("X-Forwarded-For")
	if len(values) == 0 {
		return peer
	}
	hops := strings.Split(values[len(values)-1], ",")
	return net.ParseIP(strings.TrimSpace(hops[len(hops)-1]))
}

func ipInAllowlist(list string, ip net.IP) bool {
	if ip == nil {
		return false
	}
	for _, entry := range strings.Fields(list) {
		if _, cidr, err := net.ParseCIDR(entry); err == nil {
			if cidr.Contains(ip) {
				return true
			}
		} else if allowed := net.ParseIP(entry); allowed != nil && allowed.Equal(ip) {
			return true
		}
	}
	return false
}

var dockerSubnets struct {
	sync.Mutex
	nets    []*net.IPNet
	expires time.Time
}

// localProxyPeer reports whether peer is this machine or a container on one of
// its Docker bridges, which is where Relay's global proxy connects from.
func localProxyPeer(peer net.IP) bool {
	if peer.IsLoopback() {
		return true
	}
	dockerSubnets.Lock()
	defer dockerSubnets.Unlock()
	if time.Now().After(dockerSubnets.expires) {
		dockerSubnets.nets = nil
		interfaces, _ := net.Interfaces()
		for _, i := range interfaces {
			if i.Name != "docker0" && !strings.HasPrefix(i.Name, "br-") {
				continue
			}
			addrs, _ := i.Addrs()
			for _, addr := range addrs {
				if n, ok := addr.(*net.IPNet); ok {
					dockerSubnets.nets = append(dockerSubnets.nets, n)
				}
			}
		}
		dockerSubnets.expires = time.Now().Add(5 * time.Second)
	}
	for _, n := range dockerSubnets.nets {
		if n.Contains(peer) {
			return true
		}
	}
	return false
}

// cookieSlot reads the slot from an affinity cookie: a bare slot name, or the
// session identifier followed by the slot it is pinned to.
func cookieSlot(value string) string {
	return normalizeProxySlot(value[strings.LastIndexByte(value, '.')+1:])
}

// sessionTransport sends session traffic through relayd, and straight to the
// pinned slot when relayd is not there.
type sessionTransport struct{ base http.RoundTripper }

func (t sessionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cfg, _ := req.Context().Value(routeContextKey{}).(*liveProxyRoute)
	if cfg == nil || cfg.TrafficMode != "session" || cfg.SessionURL == "" {
		return t.base.RoundTrip(req)
	}
	first := req.Clone(req.Context())
	if req.Body != nil && req.Body != http.NoBody {
		// A failed dial closes the body without reading it.
		first.Body = keepOpen{req.Body}
	}
	resp, err := t.base.RoundTrip(first)
	if err == nil || errors.Is(err, context.Canceled) || req.Context().Err() != nil {
		return resp, err
	}
	var op *net.OpError
	unsent := errors.As(err, &op) && op.Op == "dial"
	// A request that reached relayd may have run already. Only repeat reads.
	if !unsent && req.Method != http.MethodGet && req.Method != http.MethodHead {
		return nil, err
	}
	original, parseErr := url.ParseRequestURI(req.Header.Get("X-Relay-Original-Uri"))
	meta, _ := req.Context().Value(proxyTargetKey{}).(proxyTargetMeta)
	if parseErr != nil || meta.Upstream == "" {
		return nil, err
	}
	if original.Path == relayPresencePath || original.Path == relayPresenceScriptPath {
		return &http.Response{StatusCode: http.StatusNoContent, ProtoMajor: 1, ProtoMinor: 1, Request: req,
			Header: http.Header{"Cache-Control": {"no-store"}}, Body: http.NoBody}, nil
	}
	direct := req.Clone(req.Context())
	direct.URL.Scheme, direct.URL.Host = "http", meta.Upstream
	direct.URL.Path, direct.URL.RawPath, direct.URL.RawQuery = original.Path, original.RawPath, original.RawQuery
	direct.Header.Del("X-Relay-Edge-Token")
	direct.Header.Del("X-Relay-Original-Uri")
	resp, err = t.base.RoundTrip(direct)
	if err == nil {
		resp.Header.Set("X-Relay-Target", meta.Slot)
	}
	return resp, err
}

type keepOpen struct{ io.Reader }

func (keepOpen) Close() error { return nil }
