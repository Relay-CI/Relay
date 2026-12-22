package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func policyLane(t *testing.T, s *Server, access, allowlist, mode string) {
	t.Helper()
	if err := s.saveAppState(&AppState{App: "demo", Env: EnvProd, Branch: "main", Mode: mode, AccessPolicy: access, IPAllowlist: allowlist}); err != nil {
		t.Fatal(err)
	}
}

func renderDemo(t *testing.T, s *Server, mode, traffic string) string {
	t.Helper()
	text, err := s.renderEdgeProxyConfig("demo", EnvProd, "main", "green", "blue", 3000, mode, traffic, 100)
	if err != nil {
		t.Fatal(err)
	}
	return text
}

func TestEdgeConfigDecidesOnlyWhatItCanWithoutRelayd(t *testing.T) {
	s := newPreviewPortTestServer(t)
	s.httpAddr = ":8080"
	policyLane(t, s, AccessPolicyPublic, "", "port")
	if text := renderDemo(t, s, "port", "edge"); strings.Contains(text, "auth_request") {
		t.Fatal("a public lane still depends on relayd")
	}
	if text := renderDemo(t, s, "port", "session"); !strings.Contains(text, "@relay_down;") {
		t.Fatal("a public session lane has no way around relayd")
	}
	for _, access := range []string{AccessPolicyRelayLogin, AccessPolicySignedLink} {
		policyLane(t, s, access, "", "port")
		for _, traffic := range []string{"edge", "session"} {
			text := renderDemo(t, s, "port", traffic)
			if !strings.Contains(text, "auth_request /__relay/authz;") || strings.Contains(text, "= @relay_down;") {
				t.Fatalf("%s %s lane can be served without a decision", access, traffic)
			}
		}
	}
	// No address to ask: nothing may be served.
	s.httpAddr = ""
	if text := renderDemo(t, s, "port", "edge"); !strings.Contains(text, "      return 503;\n") {
		t.Fatal("protected lane is open when relayd has no address")
	}
	s.httpAddr = ":8080"
	policyLane(t, s, AccessPolicyIPAllowlist, "203.0.113.7\n10.0.0.0/8\n2001:db8::/32", "port")
	text := renderDemo(t, s, "port", "edge")
	if !strings.Contains(text, "geo $remote_addr $relay_ip_allowed") || !strings.Contains(text, "    10.0.0.0/8 1;\n") || strings.Contains(text, "auth_request") {
		t.Fatalf("allowlist not enforced by the proxy:\n%s", text)
	}
	if text := renderDemo(t, s, "traefik", "edge"); !strings.Contains(text, "geo $relay_forwarded_ip $relay_ip_allowed") {
		t.Fatal("lane behind the global proxy must use the hop that proxy added")
	}
	_ = s.db.Close()
	if p := s.laneEdgePolicy("demo", EnvProd, "main", "port"); !p.needsRelay() {
		t.Fatalf("unreadable policy treated as %s", p.Access)
	}
}

func TestAuthzRefusesWhenPolicyCannotBeRead(t *testing.T) {
	s := newPreviewPortTestServer(t)
	_ = s.db.Close()
	w := httptest.NewRecorder()
	s.handleEdgeAuthz(w, httptest.NewRequest("GET", "/api/edge/authz?app=demo&env=prod&branch=main", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("got %d", w.Code)
	}
}

func TestSignedLinkGrantsThroughTheEdgeProxy(t *testing.T) {
	s := newPreviewPortTestServer(t)
	s.apiToken = "secret"
	policyLane(t, s, AccessPolicySignedLink, "", "port")
	ask := func(original string, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/api/edge/authz?app=demo&env=prod&branch=main", nil)
		r.Header.Set("X-Original-Uri", original)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		s.handleEdgeAuthz(w, r)
		return w
	}
	secret := s.edgeSigningSecret("demo", EnvProd, "main")
	link := func(at time.Time) string {
		return strings.TrimPrefix(edgeSignedURL("http://x/page", "demo", EnvProd, "main", secret, at.Unix()), "http://x")
	}
	w := ask(link(time.Now().Add(time.Hour)), nil)
	if w.Code != 204 || len(w.Result().Cookies()) != 1 {
		t.Fatalf("valid link: %d %v", w.Code, w.Result().Cookies())
	}
	cookie := w.Result().Cookies()[0]
	if w := ask("/asset.css", cookie); w.Code != 204 || len(w.Result().Cookies()) != 0 {
		t.Fatalf("asset with grant: %d", w.Code)
	}
	forged := *cookie
	forged.Value = fmt.Sprintf("%d.%s", time.Now().Add(48*time.Hour).Unix(), strings.SplitN(cookie.Value, ".", 2)[1])
	for name, w := range map[string]*httptest.ResponseRecorder{"none": ask("/asset.css", nil), "expired": ask(link(time.Now().Add(-time.Minute)), nil), "forged": ask("/", &forged)} {
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s: %d", name, w.Code)
		}
	}
}

func TestSessionsSurviveARelaydOutage(t *testing.T) {
	s := newPreviewPortTestServer(t)
	if err := s.ensureEdgePresenceSchema(); err != nil {
		t.Fatal(err)
	}
	down := time.Now().Add(-2 * edgePresenceTTL())
	for id, at := range map[string]time.Time{"live": down, "gone": down.Add(-edgePresenceTTL() - time.Minute)} {
		if err := s.touchEdgePresence("demo", EnvProd, "main", id, "blue", at.UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.renewEdgePresence(); err != nil {
		t.Fatal(err)
	}
	n, err := s.activeOldSessions(&AppState{App: "demo", Env: EnvProd, Branch: "main", StandbySlot: "blue"}, time.Now())
	if err != nil || n != 1 {
		t.Fatalf("live sessions after the outage: %d %v", n, err)
	}
}

func TestTighteningAccessReachesTheRunningProxy(t *testing.T) {
	s, rt := lifecycleServer(t)
	s.httpAddr = ":8080"
	liveLane(t, s, rt, AppState{ActiveSlot: "blue", CurrentImage: "relay/demo:1", AccessPolicy: AccessPolicyPublic})
	w := postLane(s.handleAppConfig, `{"app":"demo","env":"prod","branch":"main","access_policy":"relay-login"}`)
	if w.Code != 200 {
		t.Fatal(w.Body)
	}
	got, _ := os.ReadFile(s.edgeProxyConfigPath("demo", EnvProd, "main"))
	if !strings.Contains(string(got), "auth_request /__relay/authz;") {
		t.Fatal("the proxy still serves the lane to everyone")
	}
}

func TestHealerRestoresARemovedProxyOnce(t *testing.T) {
	s, rt := lifecycleServer(t)
	s.httpAddr = ":8080"
	liveLane(t, s, rt, AppState{ActiveSlot: "blue", CurrentImage: "relay/demo:1", AccessPolicy: AccessPolicyRelayLogin})
	proxy := appBaseContainerName("demo", EnvProd, "main")
	states, now := map[string]*edgeHealState{}, time.Now()
	s.healEdgeProxies(states, now) // adopts the running proxy
	if len(rt.specs) != 0 || !states[proxy].synced {
		t.Fatalf("healthy proxy was replaced: %d", len(rt.specs))
	}
	rt.Remove(proxy)
	release, _ := s.claimLane("demo", EnvProd, "main")
	s.healEdgeProxies(states, now)
	if len(rt.specs) != 0 {
		t.Fatal("healed a lane that a deploy owns")
	}
	release()
	s.healEdgeProxies(states, now)
	s.healEdgeProxies(states, now)
	if len(rt.specs) != 1 || !rt.running[proxy] || rt.specs[0].PortBindings[0] != fmt.Sprintf("%d:3000", rt.port) {
		t.Fatalf("specs=%+v", rt.specs)
	}
	got, _ := os.ReadFile(s.edgeProxyConfigPath("demo", EnvProd, "main"))
	if !strings.Contains(string(got), "auth_request /__relay/authz;") {
		t.Fatal("restored proxy lost its access policy")
	}
	// A stopped lane stays down.
	if w := postLane(s.handleAppStop, demoLane); w.Code != 200 {
		t.Fatal(w.Body)
	}
	s.healEdgeProxies(states, now.Add(time.Hour))
	if rt.running[proxy] {
		t.Fatal("healer started the proxy of a stopped lane")
	}
}

func TestHealerBacksOffAndKeepsAccessRules(t *testing.T) {
	s, rt := lifecycleServer(t)
	s.httpAddr = ":8080"
	liveLane(t, s, rt, AppState{ActiveSlot: "blue", CurrentImage: "relay/demo:1", AccessPolicy: AccessPolicyRelayLogin})
	proxy := appBaseContainerName("demo", EnvProd, "main")
	s.saveLoadedEdgeConfig("demo", EnvProd, "main", "# relay-access other\nlooser rules")
	rt.fail = func(spec ContainerSpec) error { return errors.New("port is already allocated") }
	rt.Remove(proxy)
	states, now := map[string]*edgeHealState{}, time.Now()
	for i := 0; i < 2000; i++ { // almost three hours
		s.healEdgeProxies(states, now.Add(time.Duration(i)*edgeHealInterval))
	}
	if n := len(rt.specs); n < edgeHealMaxAttempts || n > edgeHealMaxAttempts+6 {
		t.Fatalf("%d attempts", n)
	}
	if got, _ := os.ReadFile(s.edgeProxyConfigPath("demo", EnvProd, "main")); strings.Contains(string(got), "looser") {
		t.Fatal("restored a config with other access rules")
	}
	rt.fail = nil
	s.healEdgeProxies(states, now.Add(24*time.Hour))
	if !rt.running[proxy] || states[proxy].failures != 0 {
		t.Fatal("did not recover")
	}
}

// Runs the generated config in a real nginx. RELAY_DOCKER_TESTS=1 enables it.
func TestEdgeConfigInRealNginx(t *testing.T) {
	if os.Getenv("RELAY_DOCKER_TESTS") != "1" {
		t.Skip("set RELAY_DOCKER_TESTS=1 to run containers")
	}
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	s := newPreviewPortTestServer(t)
	s.apiToken = "secret"
	mux := http.NewServeMux()
	mux.HandleFunc("/api/edge/authz", s.handleEdgeAuthz)
	mux.HandleFunc("/api/edge/session-proxy", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "relayd %s token=%t", r.Header.Get("X-Relay-Original-Uri"), r.Header.Get("X-Relay-Edge-Token") != "")
	})
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	s.httpAddr = fmt.Sprintf(":%d", ln.Addr().(*net.TCPAddr).Port)
	relayd := &http.Server{Handler: mux}
	go relayd.Serve(ln)
	defer relayd.Close()

	id := fmt.Sprintf("relay-edgetest-%d", time.Now().UnixNano())
	docker("network", "create", id)
	t.Cleanup(func() { exec.Command("docker", "network", "rm", id).Run() })
	echo := func(slot string) {
		conf := `events {} http { client_max_body_size 0; server { listen 3000; location / { return 200 "` + slot + ` $request_method $request_uri token=[$http_x_relay_edge_token]"; } } }`
		docker("run", "-d", "--name", id+slot, "--network", id, "--network-alias", s.slotUpstreamHost("demo", EnvProd, "main", slot), "nginx:alpine", "sh", "-c", "printf '%s' '"+conf+"' > /etc/nginx/nginx.conf; exec nginx -g 'daemon off;'")
	}
	echo("green")
	echo("blue")
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", id+"green", id+"blue").Run() })

	type lane struct{ url, name string }
	start := func(access, allow, mode, traffic string) lane {
		t.Helper()
		policyLane(t, s, access, allow, mode)
		name := fmt.Sprintf("%s-%s-%s-%s-%d", id, access, mode, traffic, len(allow))
		config := filepath.Join(s.dataDir, name+".conf")
		if err := os.WriteFile(config, []byte(renderDemo(t, s, mode, traffic)), 0644); err != nil {
			t.Fatal(err)
		}
		spec := s.edgeProxySpec("demo", EnvProd, "main", id, 0, "port", "")
		docker("create", "--name", name, "--network", id, "--add-host", "host.docker.internal:host-gateway", "--read-only", "--tmpfs", "/tmp:mode=1777", "--user", spec.User, "-v", dockerPath(config)+":/etc/nginx/nginx.conf:ro", "-p", "127.0.0.1::3000", spec.Image)
		docker("start", name)
		t.Cleanup(func() { exec.Command("docker", "rm", "-f", name).Run() })
		url := "http://" + docker("port", name, "3000")
		for i := 0; i < 100 && !runtimeHTTPReadyOnPath(strings.TrimPrefix(url, "http://"), edgeProxyHealthPath); i++ {
			time.Sleep(50 * time.Millisecond)
		}
		return lane{url, name}
	}
	get := func(l lane, method, path, body string, headers ...string) (int, string, http.Header) {
		t.Helper()
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		r, _ := http.NewRequest(method, l.url+path, rd)
		for i := 0; i+1 < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(r)
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", l.name, path, err, docker("logs", l.name))
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), resp.Header
	}
	want := func(l lane, code int, part, method, path, body string, headers ...string) {
		t.Helper()
		if c, b, _ := get(l, method, path, body, headers...); c != code || !strings.Contains(b, part) {
			t.Fatalf("%s %s %s: got %d %q, want %d %q\n%s", l.name, method, path, c, b, code, part, docker("logs", "--tail", "5", l.name))
		}
	}
	public := start(AccessPolicyPublic, "", "port", "edge")
	session := start(AccessPolicyPublic, "", "port", "session")
	login := start(AccessPolicyRelayLogin, "", "port", "edge")
	loginSession := start(AccessPolicyRelayLogin, "", "port", "session")
	denied := start(AccessPolicyIPAllowlist, "203.0.113.7", "port", "edge")
	allowed := start(AccessPolicyIPAllowlist, "0.0.0.0/0", "port", "session")
	proxied := start(AccessPolicyIPAllowlist, "203.0.113.7", "traefik", "edge")
	signed := start(AccessPolicySignedLink, "", "port", "edge")
	upload := strings.Repeat("x", 3<<20)

	policyLane(t, s, AccessPolicyPublic, "", "port") // relayd applies the stored policy
	want(public, 200, "green GET /a?b=1", "GET", "/a?b=1", "")
	want(session, 200, "relayd /a%20b?c=1 token=true", "GET", "/a%20b?c=1", "")
	policyLane(t, s, AccessPolicyRelayLogin, "", "port")
	want(login, 401, "", "GET", "/", "")
	want(loginSession, 401, "", "GET", "/", "")
	want(denied, 403, "", "GET", "/", "", "X-Real-Ip", "203.0.113.7", "X-Forwarded-For", "203.0.113.7", "CF-Connecting-IP", "203.0.113.7")
	want(proxied, 200, "green", "GET", "/", "", "X-Forwarded-For", "203.0.113.7")
	want(proxied, 403, "", "GET", "/", "", "X-Forwarded-For", "203.0.113.7, 198.51.100.1")
	policyLane(t, s, AccessPolicyIPAllowlist, "0.0.0.0/0", "port")
	want(allowed, 200, "relayd /", "GET", "/", "")
	policyLane(t, s, AccessPolicySignedLink, "", "port")
	link := strings.TrimPrefix(edgeSignedURL("http://x/", "demo", EnvProd, "main", s.edgeSigningSecret("demo", EnvProd, "main"), time.Now().Add(time.Hour).Unix()), "http://x")
	code, _, h := get(signed, "GET", link, "")
	if code != 200 || !strings.Contains(h.Get("Set-Cookie"), "relay_link_") {
		t.Fatalf("signed link: %d %v", code, h)
	}
	grant := strings.SplitN(h.Get("Set-Cookie"), ";", 2)[0]
	want(signed, 200, "green", "GET", "/style.css", "", "Cookie", grant)
	want(signed, 401, "", "GET", "/style.css", "")

	relayd.Close() // relayd is gone
	time.Sleep(200 * time.Millisecond)
	want(public, 200, "green GET /", "GET", "/", "")
	want(session, 200, "green GET /a%20b?c=1 token=[]", "GET", "/a%20b?c=1", "")
	want(session, 200, "green POST /up", "POST", "/up", upload)
	cookie := edgeCookieName("demo", EnvProd, "main") + "=abc_DEF-1.blue"
	want(session, 200, "blue GET /", "GET", "/", "", "Cookie", cookie)
	want(session, 204, "", "POST", edgePresencePath, "tab")
	want(session, 204, "", "GET", edgePresenceScriptPath, "")
	want(allowed, 200, "green", "GET", "/", "")
	want(denied, 403, "", "GET", "/", "")
	for _, l := range []lane{login, loginSession, signed} {
		want(l, 503, "access check unavailable", "GET", "/", "", "Cookie", grant, "X-Relay-Token", "secret")
	}

	ln, err = net.Listen("tcp", s.httpAddr)
	if err != nil {
		t.Fatal(err)
	}
	back := &http.Server{Handler: mux}
	go back.Serve(ln)
	defer back.Close()
	time.Sleep(200 * time.Millisecond)
	policyLane(t, s, AccessPolicyPublic, "", "port")
	want(session, 200, "relayd /", "GET", "/", "")
}

func TestParallelDeploysReserveDifferentPorts(t *testing.T) {
	s := newPreviewPortTestServer(t)
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := free.Addr().(*net.TCPAddr).Port
	_ = free.Close()
	pick := func(app string) int {
		req := DeployRequest{App: app, Env: EnvProd, Branch: "main", HostPort: port}
		s.resolvePortConflict(nil, &req, nil)
		return req.HostPort
	}
	a, b := pick("one"), pick("two")
	if a != port || b == a || b == 0 {
		t.Fatalf("two lanes that deploy at the same time got ports %d and %d", a, b)
	}
	if again := pick("one"); again != a {
		t.Fatalf("the same lane got %d after %d", again, a)
	}
	s.releaseHostPorts(appBaseContainerName("one", EnvProd, "main"))
	if got := pick("three"); got != port {
		t.Fatalf("released port was not reused: %d", got)
	}
}
