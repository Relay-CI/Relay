package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	AccessPolicyPublic      = "public"
	AccessPolicyRelayLogin  = "relay-login"
	AccessPolicySignedLink  = "signed-link"
	AccessPolicyIPAllowlist = "ip-allowlist"
)

func normalizeAccessPolicy(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case AccessPolicyPublic:
		return AccessPolicyPublic
	case "":
		return ""
	case "relay-login", "relay_login", "login", "auth":
		return AccessPolicyRelayLogin
	case "signed-link", "signed_link", "signed":
		return AccessPolicySignedLink
	case "ip-allowlist", "ip_allowlist", "allowlist":
		return AccessPolicyIPAllowlist
	default:
		return ""
	}
}

func normalizeIPAllowlist(raw string) string {
	lines := strings.FieldsFunc(raw, func(r rune) bool {
		return r == '\n' || r == '\r' || r == ',' || r == ';'
	})
	out := make([]string, 0, len(lines))
	seen := map[string]struct{}{}
	for _, line := range lines {
		entry := strings.TrimSpace(line)
		if entry == "" {
			continue
		}
		if ip := net.ParseIP(entry); ip == nil {
			if _, _, err := net.ParseCIDR(entry); err != nil {
				continue
			}
		}
		if _, ok := seen[entry]; ok {
			continue
		}
		seen[entry] = struct{}{}
		out = append(out, entry)
	}
	return strings.Join(out, "\n")
}

// requestRemoteIP is the address access rules use. Forwarded headers count only
// from a local proxy, and only the last hop, which that proxy added itself.
// X-Real-Ip is ignored: proxies in front of Relay pass on a visitor's own value.
func requestRemoteIP(r *http.Request) net.IP {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer := net.ParseIP(strings.TrimSpace(host))
	forwarded := lastForwardedFor(strings.Join(r.Header.Values("X-Forwarded-For"), ","))
	if forwarded == "" || peer == nil || !peer.IsLoopback() && !peer.IsPrivate() {
		return peer
	}
	if host, _, err := net.SplitHostPort(forwarded); err == nil {
		forwarded = host
	}
	return net.ParseIP(forwarded)
}

// lastForwardedFor returns the last (rightmost) IP in an X-Forwarded-For
// header value. The rightmost entry is appended by the closest trusted proxy
// and cannot be spoofed by the client.
func lastForwardedFor(header string) string {
	if header == "" {
		return ""
	}
	parts := strings.Split(header, ",")
	return strings.TrimSpace(parts[len(parts)-1])
}

func ipAllowedByList(raw string, ip net.IP) bool {
	if ip == nil {
		return false
	}
	for _, entry := range strings.Split(normalizeIPAllowlist(raw), "\n") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if cidrIP, cidr, err := net.ParseCIDR(entry); err == nil {
			if cidr.Contains(ip) || ip.Equal(cidrIP) {
				return true
			}
			continue
		}
		if allowed := net.ParseIP(entry); allowed != nil && allowed.Equal(ip) {
			return true
		}
	}
	return false
}

func (s *Server) edgeSigningSecret(app string, env DeployEnv, branch string) string {
	base := strings.TrimSpace(os.Getenv("RELAY_EDGE_SIGNING_SECRET"))
	if base == "" {
		base = strings.TrimSpace(os.Getenv("RELAY_SECRET_KEY"))
	}
	if base == "" {
		base = strings.TrimSpace(s.apiToken)
	}
	if base == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(base))
	_, _ = mac.Write([]byte(app))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(env))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(branch))
	return hex.EncodeToString(mac.Sum(nil))
}

// signedEdgeGrant returns the expiry and signature of a valid link for the lane,
// from the visited URL or from the cookie an earlier visit received.
func (s *Server) signedEdgeGrant(r *http.Request, app string, env DeployEnv, branch string) (exp, sig string, fromCookie bool) {
	queries := []url.Values{r.URL.Query()}
	if original, err := url.ParseRequestURI(r.Header.Get("X-Original-Uri")); err == nil {
		queries = append(queries, original.Query()) // the edge proxy asks on behalf of this URL
	}
	for _, q := range queries {
		if exp, sig = strings.TrimSpace(q.Get("relay_exp")), strings.TrimSpace(q.Get("relay_sig")); s.validEdgeSignature(app, env, branch, exp, sig) {
			return exp, sig, false
		}
	}
	if cookie, err := r.Cookie(edgeLinkCookieName(app, env, branch)); err == nil {
		if exp, sig, _ = strings.Cut(cookie.Value, "."); s.validEdgeSignature(app, env, branch, exp, sig) {
			return exp, sig, true
		}
	}
	return "", "", false
}

func (s *Server) validEdgeSignature(app string, env DeployEnv, branch, expValue, sig string) bool {
	secret := strings.TrimSpace(s.edgeSigningSecret(app, env, branch))
	if secret == "" {
		return false
	}
	if expValue == "" || sig == "" {
		return false
	}
	exp, err := strconv.ParseInt(expValue, 10, 64)
	if err != nil {
		return false
	}
	if time.Now().Unix() > exp {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(app))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(env))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(branch))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(expValue))
	expected := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(expected), []byte(sig))
}

func sharedCookieDomain(hosts ...string) string {
	var suffix []string
	for _, host := range hosts {
		host = normalizedHostname(host)
		if host == "" || net.ParseIP(host) != nil {
			continue
		}
		parts := strings.Split(host, ".")
		if len(parts) < 2 {
			continue
		}
		if suffix == nil {
			suffix = parts
			continue
		}
		i := len(suffix) - 1
		j := len(parts) - 1
		matched := []string{}
		for i >= 0 && j >= 0 && strings.EqualFold(suffix[i], parts[j]) {
			matched = append([]string{suffix[i]}, matched...)
			i--
			j--
		}
		suffix = matched
	}
	if len(suffix) < 2 {
		return ""
	}
	return strings.Join(suffix, ".")
}

func (s *Server) sessionCookieDomainForRequest(r *http.Request) string {
	override := normalizedHostname(os.Getenv("RELAY_SESSION_COOKIE_DOMAIN"))
	if override != "" {
		host := normalizedRequestHost(r)
		if host == override || strings.HasSuffix(host, "."+override) {
			return override
		}
		return ""
	}
	domain := sharedCookieDomain(s.serverDashboardHost(), s.serverBaseDomain())
	if domain == "" {
		return ""
	}
	host := normalizedRequestHost(r)
	if host == domain || strings.HasSuffix(host, "."+domain) {
		return domain
	}
	return ""
}

func (s *Server) requestHasRelayIdentity(r *http.Request) bool {
	if s.hasUsers() {
		return s.validateUserSession(r) != nil
	}
	token, _ := s.requestToken(r)
	return s.validateToken(token)
}

func (s *Server) authorizeEdgeAccess(r *http.Request, app string, env DeployEnv, branch string, accessPolicy string, ipAllowlist string) (int, string) {
	if accessPolicy = normalizeAccessPolicy(accessPolicy); accessPolicy == "" {
		accessPolicy = s.lanePolicy(env).DefaultAccessPolicy
	}
	switch accessPolicy {
	case AccessPolicyPublic:
		return http.StatusNoContent, ""
	case AccessPolicyRelayLogin:
		if s.requestHasRelayIdentity(r) {
			return http.StatusNoContent, ""
		}
		return http.StatusUnauthorized, "relay login required"
	case AccessPolicySignedLink:
		if exp, _, _ := s.signedEdgeGrant(r, app, env, branch); exp != "" {
			return http.StatusNoContent, ""
		}
		return http.StatusUnauthorized, "signed link required"
	case AccessPolicyIPAllowlist:
		if ipAllowedByList(ipAllowlist, requestRemoteIP(r)) {
			return http.StatusNoContent, ""
		}
		return http.StatusForbidden, "ip not allowed"
	default:
		return http.StatusForbidden, "unsupported access policy"
	}
}

func (s *Server) handleEdgeAuthz(w http.ResponseWriter, r *http.Request) {
	app := strings.TrimSpace(r.URL.Query().Get("app"))
	env := normalizeDeployEnv(r.URL.Query().Get("env"))
	branch := strings.TrimSpace(r.URL.Query().Get("branch"))
	if app == "" || env == "" || branch == "" {
		httpError(w, 400, "app, env, branch required")
		return
	}
	// The edge proxy tells an answer from relayd apart from an outage by this.
	w.Header().Set(edgeControlHeader, "up")
	route, err := s.edgeRouteFor(app, env, branch)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		httpError(w, http.StatusServiceUnavailable, "access policy unavailable")
		return
	}
	accessPolicy := ""
	ipAllowlist := ""
	if route != nil {
		accessPolicy = route.state.AccessPolicy
		ipAllowlist = route.state.IPAllowlist
	}
	if accessPolicy = normalizeAccessPolicy(accessPolicy); accessPolicy == "" {
		accessPolicy = s.lanePolicy(env).DefaultAccessPolicy
	}
	status, msg := s.authorizeEdgeAccess(r, app, env, branch, accessPolicy, ipAllowlist)
	if status != http.StatusNoContent {
		httpError(w, status, msg)
		return
	}
	if accessPolicy == AccessPolicySignedLink {
		// The page's own assets and links carry no signature.
		if exp, sig, fromCookie := s.signedEdgeGrant(r, app, env, branch); exp != "" && !fromCookie {
			until, _ := strconv.ParseInt(exp, 10, 64)
			http.SetCookie(w, &http.Cookie{Name: edgeLinkCookieName(app, env, branch), Value: exp + "." + sig, Path: "/",
				HttpOnly: true, SameSite: http.SameSiteLaxMode, Expires: time.Unix(until, 0),
				Secure: strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")})
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func edgeAuthProxyURL(relayPort int, app string, env DeployEnv, branch string, host string) string {
	if relayPort <= 0 || strings.TrimSpace(host) == "" {
		return ""
	}
	return fmt.Sprintf("http://%s:%d%s", host, relayPort, edgeAuthPath(app, env, branch))
}

func edgeAuthPath(app string, env DeployEnv, branch string) string {
	return fmt.Sprintf("/api/edge/authz?app=%s&env=%s&branch=%s",
		url.QueryEscape(app),
		url.QueryEscape(string(env)),
		url.QueryEscape(branch),
	)
}
