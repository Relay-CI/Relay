package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// Edge access policy.
//
// Public and IP-allowlist lanes are decided inside the edge proxy, so they
// serve while relayd is down. Login and signed-link lanes ask relayd for every
// request and are refused when it cannot answer.

const (
	edgeControlHeader = "X-Relay-Control"
	edgeAccessHeader  = "X-Relay-Access"
)

type edgePolicy struct {
	Access    string
	Allowlist string
	// TrustForwarded is set when only Relay's global proxy can reach the lane,
	// so the last X-Forwarded-For hop is the one that proxy added.
	TrustForwarded bool
}

func (p edgePolicy) needsRelay() bool {
	return p.Access != AccessPolicyPublic && p.Access != AccessPolicyIPAllowlist
}

// signature identifies the access rules a rendered config enforces.
func (p edgePolicy) signature() string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\n%s\n%t", p.Access, p.Allowlist, p.TrustForwarded)))
	return hex.EncodeToString(sum[:8])
}

// laneEdgePolicy returns the rules the lane's edge proxy must enforce. When
// they cannot be read, every request needs relayd's decision.
func (s *Server) laneEdgePolicy(app string, env DeployEnv, branch, mode string) edgePolicy {
	mode = strings.ToLower(strings.TrimSpace(mode))
	p := edgePolicy{Access: s.lanePolicy(env).DefaultAccessPolicy, TrustForwarded: mode != "" && mode != "port"}
	if s.db == nil {
		return p
	}
	st, err := s.getAppState(app, env, branch)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		p.Access = AccessPolicyRelayLogin
		return p
	}
	if st != nil {
		p.Access = firstNonEmpty(normalizeAccessPolicy(st.AccessPolicy), p.Access)
		if p.Access == AccessPolicyIPAllowlist {
			p.Allowlist = normalizeIPAllowlist(st.IPAllowlist)
		}
	}
	return p
}

// nginxAllowlist renders the entries for a geo block. Entries are parsed and
// printed again, so nothing from the setting reaches the config verbatim.
func nginxAllowlist(raw string) string {
	var b strings.Builder
	seen := map[string]bool{}
	for _, entry := range strings.Fields(raw) {
		value := ""
		if _, cidr, err := net.ParseCIDR(entry); err == nil {
			value = cidr.String()
		} else if ip := net.ParseIP(entry); ip != nil {
			value = ip.String()
		}
		if value != "" && !seen[value] {
			seen[value] = true
			b.WriteString("    " + value + " 1;\n")
		}
	}
	return b.String()
}

func edgeLinkCookieName(app string, env DeployEnv, branch string) string {
	return fmt.Sprintf("relay_link_%s_%s_%s", safe(app), safe(string(env)), safe(branch))
}

// renewEdgePresence keeps the sessions that were live when relayd stopped.
// Their heartbeats had nowhere to go, and expiring them would cut a drain
// short or move visitors to another version.
func (s *Server) renewEdgePresence() error {
	if err := s.ensureEdgePresenceSchema(); err != nil {
		return err
	}
	if err := s.flushEdgePresence(); err != nil {
		return err
	}
	defer s.forgetEdgePresence()
	_, err := s.db.Exec(`UPDATE edge_presence SET last_seen_at=?
		WHERE last_seen_at >= (SELECT MAX(last_seen_at) FROM edge_presence) - ?`,
		time.Now().UnixMilli(), edgePresenceTTL().Milliseconds())
	return err
}

// totalEdgeRequests counts requests relayd is proxying right now.
func totalEdgeRequests() int {
	edgeRequests.mu.Lock()
	defer edgeRequests.mu.Unlock()
	total := 0
	for _, n := range edgeRequests.counts {
		total += n
	}
	return total
}

// waitForEdgeAccess returns once new connections get the given access rules.
// nginx reloads in the background, and its old workers keep accepting for
// about 100 ms after the new ones start.
func (s *Server) waitForEdgeAccess(container, signature string) {
	port := s.runtime.PublishedPort(container, 3000)
	if port <= 0 {
		time.Sleep(500 * time.Millisecond)
		return
	}
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	deadline := time.Now().Add(3 * time.Second)
	for current := 0; current < 10 && time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, edgeProxyHealthPath))
		if err != nil {
			current = 0
			continue
		}
		_ = resp.Body.Close()
		if resp.Header.Get(edgeAccessHeader) == signature {
			current++
		} else {
			current = 0
		}
	}
}
