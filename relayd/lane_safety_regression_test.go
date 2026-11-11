package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestIsPublicIP(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8":                true,
		"2606:4700:4700::1111":   true,
		"127.0.0.1":              false,
		"10.1.2.3":               false,
		"172.16.0.1":             false,
		"192.168.1.10":           false,
		"169.254.169.254":        false, // cloud metadata
		"100.64.0.1":             false,
		"0.0.0.0":                false,
		"::1":                    false,
		"fd00::1":                false,
		"fe80::1":                false,
		"::ffff:127.0.0.1":       false,
		"::ffff:169.254.169.254": false,
		"64:ff9b::7f00:1":        false,
	} {
		if got := isPublicIP(net.ParseIP(addr)); got != want {
			t.Errorf("isPublicIP(%s) = %t, want %t", addr, got, want)
		}
	}
	if isPublicIP(nil) {
		t.Error("an unparseable address must not count as public")
	}
}

func TestValidateNotificationWebhooks(t *testing.T) {
	t.Setenv("RELAY_ALLOW_PRIVATE_WEBHOOKS", "")
	if err := validateNotificationWebhooks("https://hooks.example.com/relay\nhttp://203.0.114.9/x"); err != nil {
		t.Fatalf("public webhooks rejected: %v", err)
	}
	for _, bad := range []string{
		"http://127.0.0.1:8080/admin",
		"http://localhost/x",
		"http://169.254.169.254/latest/meta-data/",
		"http://[::1]:9000/",
		"http://10.0.0.5/hook",
		"file:///etc/passwd",
		"gopher://example.com/",
	} {
		if err := validateNotificationWebhooks(bad); err == nil {
			t.Errorf("webhook %q accepted", bad)
		}
	}
	t.Setenv("RELAY_ALLOW_PRIVATE_WEBHOOKS", "true")
	if err := validateNotificationWebhooks("http://10.0.0.5/hook"); err != nil {
		t.Fatalf("opt-out did not allow an internal receiver: %v", err)
	}
	if err := validateNotificationWebhooks("file:///etc/passwd"); err == nil {
		t.Fatal("opt-out must still require http or https")
	}
}

func TestNotificationWebhookClientRefusesInternalAddresses(t *testing.T) {
	hits := 0
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer internal.Close()

	t.Setenv("RELAY_ALLOW_PRIVATE_WEBHOOKS", "")
	// Both a literal loopback address and a hostname that resolves to one.
	for _, target := range []string{internal.URL, strings.Replace(internal.URL, "127.0.0.1", "localhost", 1)} {
		resp, err := notificationWebhookClient().Post(target, "application/json", strings.NewReader("{}"))
		if err == nil {
			_ = resp.Body.Close()
			t.Fatalf("request to %s was delivered", target)
		}
	}
	if hits != 0 {
		t.Fatalf("internal server received %d request(s)", hits)
	}

	t.Setenv("RELAY_ALLOW_PRIVATE_WEBHOOKS", "true")
	resp, err := notificationWebhookClient().Post(internal.URL, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("opt-out did not allow delivery: %v", err)
	}
	_ = resp.Body.Close()
	if hits != 1 {
		t.Fatalf("expected one delivery with the opt-out, got %d", hits)
	}
}

func TestConfigSaveRejectsInternalWebhook(t *testing.T) {
	t.Setenv("RELAY_ALLOW_PRIVATE_WEBHOOKS", "")
	s := newPreviewPortTestServer(t)
	body := `{"app":"demo","env":"prod","branch":"main","notification_webhooks":"http://169.254.169.254/latest/meta-data/"}`
	w := httptest.NewRecorder()
	s.handleAppConfig(w, httptest.NewRequest(http.MethodPost, "/api/apps/config", strings.NewReader(body)))
	if w.Code != 400 {
		t.Fatalf("internal webhook saved: %d %s", w.Code, w.Body.String())
	}
}

// A leftover intent must only finish its slot switch. It must not put back the
// hosts, image or other settings the lane had when the intent was written.
func TestRolloutIntentReplayKeepsCurrentLaneSettings(t *testing.T) {
	s := newPreviewPortTestServer(t)
	rt := s.runtime.(*mockRuntime)
	const app = "demo"
	old := &AppState{
		App: app, Env: EnvProd, Branch: "main", Engine: EngineDocker, Mode: "traefik",
		HostPort: 3002, ServicePort: 3000, TrafficMode: "edge", TrafficSplitPercent: 100,
		CurrentImage: "relay/demo:1", PublicHost: "www.demo.com", PublicHosts: []string{"www.demo.com"},
		ActiveSlot: "green", StandbySlot: "blue", MemLimit: "256m",
	}
	raw, err := jsonMarshalForTest(old)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO lane_rollout_intents(app,env,branch,planned_state,created_at) VALUES(?,?,?,?,?)`,
		app, "prod", "main", raw, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	// Since then the lane was reconfigured and redeployed.
	if err := s.saveAppState(&AppState{
		App: app, Env: EnvProd, Branch: "main", Engine: EngineDocker, Mode: "traefik",
		HostPort: 3002, ServicePort: 3000, TrafficMode: "edge", TrafficSplitPercent: 100,
		CurrentImage: "relay/demo:2", PublicHost: "www.demo.com", PublicHosts: []string{"www.demo.com", "demo.com"},
		ActiveSlot: "green", MemLimit: "1g",
	}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{appSlotContainerName(app, EnvProd, "main", "green"), appSlotContainerName(app, EnvProd, "main", "blue"), appBaseContainerName(app, EnvProd, "main")} {
		rt.running[name] = true
	}

	s.reconcileLaneRolloutIntents()

	got, err := s.getAppState(app, EnvProd, "main")
	if err != nil {
		t.Fatal(err)
	}
	if hosts := strings.Join(got.PublicHosts, ","); hosts != "www.demo.com,demo.com" {
		t.Errorf("intent replay restored old hosts: %s", hosts)
	}
	if got.CurrentImage != "relay/demo:2" || got.MemLimit != "1g" {
		t.Errorf("intent replay restored old settings: image=%s mem=%s", got.CurrentImage, got.MemLimit)
	}
	if got.ActiveSlot != "green" || got.StandbySlot != "blue" {
		t.Errorf("intent slot transition not applied: active=%s standby=%s", got.ActiveSlot, got.StandbySlot)
	}
	var left int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM lane_rollout_intents`).Scan(&left)
	if left != 0 {
		t.Errorf("intent not cleared: %d", left)
	}
}

func TestAbandonedRolloutIntentExpires(t *testing.T) {
	s := newPreviewPortTestServer(t)
	raw, err := jsonMarshalForTest(&AppState{App: "demo", Env: EnvProd, Branch: "main", Engine: EngineDocker, ActiveSlot: "green"})
	if err != nil {
		t.Fatal(err)
	}
	insert := func(age time.Duration) {
		if _, err := s.db.Exec(`INSERT OR REPLACE INTO lane_rollout_intents(app,env,branch,planned_state,created_at) VALUES(?,?,?,?,?)`,
			"demo", "prod", "main", raw, time.Now().Add(-age).UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	count := func() (n int) {
		_ = s.db.QueryRow(`SELECT COUNT(*) FROM lane_rollout_intents`).Scan(&n)
		return n
	}
	insert(time.Minute)
	s.reconcileLaneRolloutIntents()
	if count() != 1 {
		t.Fatal("a recent intent whose candidate is not up yet was dropped")
	}
	insert(2 * rolloutIntentMaxAge)
	s.reconcileLaneRolloutIntents()
	if count() != 0 {
		t.Fatal("an abandoned intent was kept")
	}
}

// Settings saved while the candidate is still starting must survive the swap.
func TestSwapKeepsHostsSavedDuringReadinessWait(t *testing.T) {
	s := newPreviewPortTestServer(t)
	rt := s.runtime.(*mockRuntime)
	const app = "demo"
	if err := s.saveAppState(&AppState{
		App: app, Env: EnvProd, Branch: "main", Engine: EngineDocker, Mode: "traefik",
		HostPort: 3002, ServicePort: 3000, TrafficMode: "edge", TrafficSplitPercent: 100,
		CurrentImage: "relay/demo:1", ActiveSlot: "blue",
		PublicHost: "www.demo.com", PublicHosts: []string{"www.demo.com"},
	}); err != nil {
		t.Fatal(err)
	}
	saved := false
	ready := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The readiness probe is the wait; save new hosts while it is in flight.
		if !saved && r.Header.Get("User-Agent") == "Relay-Readiness/1" {
			saved = true
			st, err := s.getAppState(app, EnvProd, "main")
			if err == nil {
				st.PublicHosts = []string{"www.demo.com", "demo.com"}
				_ = s.saveAppState(st)
			}
		}
		w.WriteHeader(200)
	}))
	defer ready.Close()
	_, portS, _ := net.SplitHostPort(strings.TrimPrefix(ready.URL, "http://"))
	port, _ := strconv.Atoi(portS)
	for _, name := range []string{appSlotContainerName(app, EnvProd, "main", "blue"), appSlotContainerName(app, EnvProd, "main", "green"), appBaseContainerName(app, EnvProd, "main")} {
		rt.running[name] = true
		rt.published[name] = port
	}

	req := DeployRequest{App: app, Env: EnvProd, Branch: "main", PublicHost: "www.demo.com", Mode: "traefik", HostPort: 3002, ServicePort: 3000, TrafficMode: "edge"}
	if err := s.swapContainer(nil, req, "relay/demo:2", "", map[string]string{}); err != nil {
		t.Fatalf("swap: %v", err)
	}
	if !saved {
		t.Fatal("test did not exercise the readiness wait")
	}
	got, err := s.getAppState(app, EnvProd, "main")
	if err != nil {
		t.Fatal(err)
	}
	if hosts := strings.Join(got.PublicHosts, ","); hosts != "www.demo.com,demo.com" {
		t.Fatalf("swap overwrote hosts saved during the wait: %s", hosts)
	}
	if got.ActiveSlot != "green" {
		t.Fatalf("swap did not record the new slot: %s", got.ActiveSlot)
	}
}
