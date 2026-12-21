package main

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

type failingCompanionRuntime struct {
	mockRuntime
	ensureErr error
	runErr    error
}

func (r *failingCompanionRuntime) EnsureNetwork(string) error {
	return r.ensureErr
}

func (r *failingCompanionRuntime) RunDetached(ContainerSpec) error {
	return r.runErr
}

func TestOrchestrateCompanionsStartsAndPersistsService(t *testing.T) {
	s := newPreviewPortTestServer(t)
	result, err := s.orchestrateCompanions(
		nil,
		"demo",
		EnvDev,
		"main",
		[]ServiceConfig{{Name: "cache", Type: "redis"}},
		false,
		true,
		companionFailureFatal,
	)
	if err != nil {
		t.Fatalf("orchestrate companions: %v", err)
	}
	if result.NetworkName != "relay-demo-dev-main" {
		t.Fatalf("network = %q", result.NetworkName)
	}
	if result.Environment["CACHE_URL"] == "" {
		t.Fatalf("missing companion environment: %#v", result.Environment)
	}
	stored, err := s.getProjectService("demo", string(EnvDev), "main", "cache")
	if err != nil {
		t.Fatalf("get persisted companion: %v", err)
	}
	if stored.Type != "redis" || stored.EnvKey != "CACHE_URL" {
		t.Fatalf("unexpected persisted companion: %#v", stored)
	}
}

func TestOrchestrateCompanionsKeepsCallerFailurePolicy(t *testing.T) {
	service := []ServiceConfig{{Name: "cache", Type: "redis"}}

	t.Run("manual operations fail", func(t *testing.T) {
		s := newPreviewPortTestServer(t)
		runtime := &failingCompanionRuntime{
			mockRuntime: mockRuntime{running: map[string]bool{}, exists: map[string]bool{}, published: map[string]int{}},
			ensureErr:   errors.New("network unavailable"),
		}
		s.runtime = runtime
		if _, err := s.orchestrateCompanions(nil, "demo", EnvDev, "main", service, false, true, companionFailureFatal); err == nil {
			t.Fatal("expected fatal orchestration error")
		}
	})

	t.Run("deploy logs and continues", func(t *testing.T) {
		s := newPreviewPortTestServer(t)
		runtime := &failingCompanionRuntime{
			mockRuntime: mockRuntime{running: map[string]bool{}, exists: map[string]bool{}, published: map[string]int{}},
			ensureErr:   errors.New("network unavailable"),
		}
		s.runtime = runtime
		if _, err := s.orchestrateCompanions(nil, "demo", EnvDev, "main", service, false, true, companionFailureWarning); err != nil {
			t.Fatalf("warning policy returned error: %v", err)
		}
	})
}

func TestPostgresCompanionCredentials(t *testing.T) {
	s := newPreviewPortTestServer(t)
	svc := ServiceConfig{Name: "db", Type: "postgres", Env: map[string]string{"POSTGRES_USER": "app@host", "POSTGRES_PASSWORD": "p:a/@#?%", "POSTGRES_DB": "my db"}}
	var logs []string
	log := func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
	result, err := s.orchestrateCompanions(log, "demo", EnvDev, "main", []ServiceConfig{svc}, false, true, companionFailureFatal)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(result.Environment["DB_URL"])
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := u.User.Password()
	if pw != svc.Env["POSTGRES_PASSWORD"] || u.User.Username() != "app@host" || u.Path != "/my db" {
		t.Fatal("credentials did not round-trip")
	}
	state, err := s.getProjectService("demo", "dev", "main", "db")
	if err != nil || state.EnvVal != "" || strings.Contains(strings.Join(logs, "\n"), "postgres://") {
		t.Fatal("connection URL persisted or logged")
	}
	for _, mounts := range [][]string{nil, {"my-data:/var/lib/postgresql/data"}} {
		svc.Volumes = mounts
		args := strings.Join(serviceBaseArgs(svc, "data"), "\n")
		for k, v := range svc.Env {
			if !strings.Contains(args, k+"="+v) {
				t.Errorf("missing %s", k)
			}
		}
	}
}
func TestPostgresStartupError(t *testing.T) {
	if databaseStartupError("FATAL: password authentication failed (SQLSTATE 28P01)") == nil || databaseStartupError("connection refused") != nil {
		t.Fatal("wrong startup diagnosis")
	}
}
