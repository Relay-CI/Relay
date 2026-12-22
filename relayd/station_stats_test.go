package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func TestStationStats(t *testing.T) {
	s, ok := parseStationSample("42 (server (app) worker) S 1 2 3 4 5 6 7 8 9 10 25 13 0 0 0 0 0 0 91 20000 4")
	if !ok || s.ticks != 38 || s.start != "91" || s.rss != int64(4*os.Getpagesize()) {
		t.Fatalf("%+v", s)
	}
	if _, ok := parseStationSample("42 (gone) Z"); ok {
		t.Fatal("invalid sample")
	}
}
func TestStationEnginePreference(t *testing.T) {
	t.Setenv("RELAY_DEFAULT_ENGINE", "station")
	if firstNonEmptyEngine("") != EngineStation || firstNonEmptyEngine("docker") != EngineDocker {
		t.Fatal("default override")
	}
	t.Setenv("RELAY_DEFAULT_ENGINE", "")
	if firstNonEmptyEngine("", EngineStation) != EngineStation || firstNonEmptyEngine("") != EngineDocker {
		t.Fatal("lost lane preference")
	}
	if stationProbeDelay(0) != 20*time.Millisecond || stationProbeDelay(12) != 500*time.Millisecond {
		t.Fatal("probe backoff")
	}
}

func TestStationEndpointReady(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(204)
			return
		}
		w.WriteHeader(503)
	}))
	defer server.Close()
	rec := &stationContainerRecord{PID: os.Getpid(), Port: server.Listener.Addr().(*net.TCPAddr).Port}
	if !stationEndpointReady(rec, 3000, "/health") || stationEndpointReady(rec, 3000, "/bad") {
		t.Fatal("configured endpoint must return 2xx")
	}
	rec.IP = "127.0.0.1"
	if !stationEndpointReady(rec, rec.Port, "/health") {
		t.Fatal("failed bridge probe")
	}
}
