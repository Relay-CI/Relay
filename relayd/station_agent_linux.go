//go:build linux

package main

// Linux agent: relayd talks to a local Station daemon over its Unix socket
// (/run/station/station.sock, or STATION_SOCKET). One persistent connection
// pool replaces spawning the station CLI for every run, stop, readiness
// probe and proxy switch. When no daemon is reachable, getStationAgent
// returns (nil, nil) and callers use the CLI exactly as before.

import (
	"context"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

var (
	agentMu   sync.Mutex
	agentSing *stationAgent
	agentNext time.Time // next reconnect attempt after a failure
)

func stationSocketPath() string {
	if p := strings.TrimSpace(os.Getenv("STATION_SOCKET")); p != "" {
		return p
	}
	return "/run/station/station.sock"
}

func getStationAgent() (*stationAgent, error) {
	if os.Getenv("RELAY_STATION_DAEMON") == "0" {
		return nil, nil
	}
	agentMu.Lock()
	defer agentMu.Unlock()
	if agentSing != nil {
		return agentSing, nil
	}
	if time.Now().Before(agentNext) {
		return nil, nil
	}
	sock := stationSocketPath()
	if _, err := os.Stat(sock); err != nil {
		agentNext = time.Now().Add(5 * time.Second)
		return nil, nil
	}
	a := &stationAgent{base: "http://station"}
	a.http = newAgentHTTPClient(a, &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		},
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
	})
	if !a.healthy() {
		agentNext = time.Now().Add(5 * time.Second)
		return nil, nil
	}
	agentSing = a
	return a, nil
}

func resetStationAgent() {
	agentMu.Lock()
	defer agentMu.Unlock()
	agentSing = nil
	agentNext = time.Time{}
}

func (a *stationAgent) refreshToken() {}

func stationAgentHealthy() bool {
	a, err := getStationAgent()
	return err == nil && a != nil && a.healthy()
}

func wslAvailableForAgent() bool { return false }

func startStationAgentBackground() {}

// toWSLPath is the identity on Linux: paths are already native.
func toWSLPath(p string) string { return p }
