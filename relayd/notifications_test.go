package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNotificationDelivery(t *testing.T) {
	old := notificationRetryDelays
	notificationRetryDelays = []time.Duration{0, 0, 0}
	t.Cleanup(func() { notificationRetryDelays = old })
	for _, tc := range []struct {
		name   string
		codes  []int
		calls  int
		failed bool
	}{
		{"retries server errors", []int{500, 429, 200}, 3, false},
		{"gives up", []int{500, 500, 500}, 3, true},
		{"does not repeat a rejection", []int{400}, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, ids := 0, map[string]bool{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if r.Header.Get("X-Relay-Signature-256") != signNotification("k", r.Header.Get("X-Relay-Timestamp"), body) {
					t.Error("bad signature")
				}
				ids[r.Header.Get("X-Relay-Delivery")] = true
				w.WriteHeader(tc.codes[calls])
				calls++
			}))
			defer srv.Close()
			err := deliverNotification(srv.Client(), srv.URL+"/secret-path", "deploy.failed", "x", []byte(`{"a":1}`), "k")
			if calls != tc.calls || (err != nil) != tc.failed || len(ids) != 1 {
				t.Fatalf("calls=%d ids=%d err=%v", calls, len(ids), err)
			}
		})
	}
	err := deliverNotification(http.DefaultClient, "http://127.0.0.1:1/secret-path", "e", "x", nil, "")
	if err == nil || strings.Contains(err.Error(), "secret-path") {
		t.Fatalf("the URL must stay out of the log: %v", err)
	}
}

func TestChatNotificationFormats(t *testing.T) {
	if got := string(chatNotificationBody("https://hooks.slack.com/services/a", "<!channel>")); strings.Contains(got, "<!channel>") || !strings.Contains(got, `"text"`) {
		t.Fatalf("slack: %s", got)
	}
	if got := string(chatNotificationBody("https://discord.com/api/webhooks/1/x", "hi @everyone")); !strings.Contains(got, `"content"`) || !strings.Contains(got, `"parse":[]`) {
		t.Fatalf("discord: %s", got)
	}
	for _, plain := range []string{"https://example.com/api/x", "https://hooks.slack.com.evil.test/x"} {
		if chatNotificationBody(plain, "x") != nil {
			t.Fatalf("%s is not a chat service", plain)
		}
	}
}

func TestNotificationSecretIsPerLane(t *testing.T) {
	s := newPreviewPortTestServer(t)
	if s.notificationSigningSecret("a", EnvProd, "main") != "" {
		t.Fatal("signed without a key")
	}
	s.setRelaySecretKey("k", "env")
	if s.notificationSigningSecret("a", EnvProd, "main") == s.notificationSigningSecret("b", EnvProd, "main") {
		t.Fatal("lanes share a signing secret")
	}
}
