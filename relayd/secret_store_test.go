package main

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func insertSecret(t *testing.T, s *Server, key, value string) {
	t.Helper()
	if _, err := s.db.Exec(`INSERT OR REPLACE INTO app_secrets (app, env, branch, key, value) VALUES ('demo','prod','main',?,?)`, key, value); err != nil {
		t.Fatal(err)
	}
}

func TestSecretKeyIsGeneratedOnceInItsOwnFile(t *testing.T) {
	s := newPreviewPortTestServer(t)
	first, source, err := loadRelaySecretKey(s.db, s.dataDir, "")
	if err != nil || source != "file" || len(first) < 40 {
		t.Fatalf("got %q from %q (%v)", first, source, err)
	}
	second, _, err := loadRelaySecretKey(s.db, s.dataDir, "")
	if err != nil || second != first {
		t.Fatalf("key changed on restart: %v", err)
	}
	if got, source, _ := loadRelaySecretKey(s.db, s.dataDir, " from-env "); got != "from-env" || source != "env" {
		t.Fatalf("environment must win, got %q from %q", got, source)
	}
}

func TestSecretKeyMovesOutOfTheDatabase(t *testing.T) {
	s := newPreviewPortTestServer(t)
	const key = "older-dashboard-passphrase"
	if _, err := s.db.Exec(`INSERT INTO server_config (key, value) VALUES ('relay_secret_key', ?)`, key); err != nil {
		t.Fatal(err)
	}
	got, source, err := loadRelaySecretKey(s.db, s.dataDir, "")
	if err != nil || got != key || source != "file" {
		t.Fatalf("got %q from %q (%v)", got, source, err)
	}
	if s.serverConfigGet("relay_secret_key") != "" {
		t.Fatal("key is still in the database")
	}
	files, _ := filepath.Glob(filepath.Join(s.dataDir, "relayd-test.db*"))
	for _, file := range files {
		if content, err := os.ReadFile(file); err == nil && bytes.Contains(content, []byte(key)) {
			t.Fatalf("%s still contains the key", filepath.Base(file))
		}
	}
}

func TestMissingKeyIsNotReplacedWhileSecretsExist(t *testing.T) {
	s := newPreviewPortTestServer(t)
	s.setRelaySecretKey("lost", "env")
	enc, _ := s.encryptSecret("value")
	insertSecret(t, s, "TOKEN", enc)
	key, _, err := loadRelaySecretKey(s.db, s.dataDir, "")
	if err != nil || key != "" {
		t.Fatalf("got key %q (%v)", key, err)
	}
	if _, err := os.Stat(filepath.Join(s.dataDir, relaySecretKeyFile)); !os.IsNotExist(err) {
		t.Fatal("a key was generated that cannot read the stored secrets")
	}
}

func TestSecretsAreNeverSavedOrReadWithoutTheRightKey(t *testing.T) {
	s := newPreviewPortTestServer(t)
	post := func() int {
		req := httptest.NewRequest(http.MethodPost, "/api/apps/secrets", strings.NewReader(`{"app":"demo","env":"prod","branch":"main","key":"A","value":"plain"}`))
		rec := httptest.NewRecorder()
		s.handleAppSecrets(rec, req)
		return rec.Code
	}
	if code := post(); code != http.StatusConflict {
		t.Fatalf("saved a secret without a key: %d", code)
	}
	s.setRelaySecretKey("right", "env")
	if code := post(); code != http.StatusOK {
		t.Fatalf("save failed: %d", code)
	}

	s.setRelaySecretKey("wrong", "env")
	if _, err := s.getAppSecrets("demo", EnvProd, "main"); !errors.Is(err, errSecretUnreadable) || !strings.Contains(err.Error(), "secret A") {
		t.Fatalf("got %v", err)
	}
	if _, err := s.buildAppContainerSpec(s.runtime, "demo", EnvProd, "main", "c", "i", 80, "", nil); err == nil {
		t.Fatal("a container would start without its secrets")
	}
	rec := httptest.NewRecorder()
	s.handleAppSecrets(rec, httptest.NewRequest(http.MethodGet, "/api/apps/secrets?app=demo&env=prod&branch=main", nil))
	if rec.Code != http.StatusConflict || strings.Contains(rec.Body.String(), "enc:") {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	if check := s.secretKeyCheck(); check.Status != "error" {
		t.Fatalf("doctor reports %+v", check)
	}
}

func TestPlainTextSecretsAreEncryptedAtStartup(t *testing.T) {
	s := newPreviewPortTestServer(t)
	s.setRelaySecretKey("key", "file")
	enc, _ := s.encryptSecret("already")
	insertSecret(t, s, "OLD", "plain-value")
	insertSecret(t, s, "EMPTY", "")
	insertSecret(t, s, "NEW", enc)
	if n, err := s.protectStoredSecrets(); err != nil || n != 1 {
		t.Fatalf("converted %d (%v)", n, err)
	}
	got, err := s.getAppSecrets("demo", EnvProd, "main")
	if err != nil || got["OLD"] != "plain-value" || got["NEW"] != "already" || got["EMPTY"] != "" {
		t.Fatalf("got %v (%v)", got, err)
	}
	if n, err := s.protectStoredSecrets(); err != nil || n != 0 {
		t.Fatalf("second run converted %d (%v)", n, err)
	}

	insertSecret(t, s, "LATE", "still-plain")
	s.setRelaySecretKey("other", "file")
	if n, err := s.protectStoredSecrets(); err == nil || n != 0 {
		t.Fatalf("mixed two keys: %d (%v)", n, err)
	}
}
