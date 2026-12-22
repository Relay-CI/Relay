//go:build windows

package main

// stationAgent — Windows-side client for the long-lived vessel daemon inside WSL2.
//
// Architecture:
//   relayd (Windows)  ──TCP──►  vessel daemon (WSL2 Linux)
//                     127.0.0.1:<port>     /tmp/relay-station-agent.port
//
// WSL2 automatically forwards TCP ports bound inside the Linux VM to the
// same address on Windows, so the Windows HTTP client dials normally.
//
// Lifecycle:
//   1. ensureStationAgent() is called lazily on first WSL2 build/snapshot op.
//   2. Agent reads /tmp/relay-station-agent.port via a single wslRun call.
//   3. If the port is missing or stale, the agent starts the daemon via a
//      detached wsl.exe invocation and polls until /health responds.
//   4. All subsequent calls reuse the HTTP connection pool — no wsl.exe spawn.
//
// Fallback: if the agent cannot be initialised the caller gracefully falls
// back to the legacy wsl.exe-per-operation path already in runtime_vessel.go.

import (
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	stationAgentPortFile   = "/tmp/relay-station-agent.port"
	stationAgentTokenFile  = "/tmp/relay-station-agent.token"
	stationAgentStartupMax = 30 * time.Second
)

var (
	agentMu   sync.Mutex
	agentOnce sync.Once
	agentSing *stationAgent
	agentErr  error
)

// getStationAgent returns the initialized singleton, starting the daemon when
// needed.  Returns (nil, err) if the agent cannot be initialised; the caller
// should fall back to the legacy wsl.exe path in that case.
//
// agentMu is held across agentOnce.Do to prevent a data race with
// resetStationAgent, which replaces agentOnce under the same lock.  Callers
// that race during a 30 s init simply block on the mutex — the same behaviour
// they'd see blocking inside sync.Once — so there is no throughput regression.
func getStationAgent() (*stationAgent, error) {
	agentMu.Lock()
	defer agentMu.Unlock()
	agentOnce.Do(func() {
		distro := vesselWSLDistro()
		if distro == "" {
			agentErr = fmt.Errorf("no WSL2 distro available")
			return
		}
		a := &stationAgent{distro: distro}
		a.http = newAgentHTTPClient(a, &http.Transport{
			DialContext:         (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
			MaxIdleConnsPerHost: 4,
		})
		agentErr = a.ensureRunning()
		if agentErr == nil {
			agentSing = a
		}
	})
	return agentSing, agentErr
}

// resetStationAgent drops the cached agent so the next getStationAgent call
// re-initialises from scratch.  Call after unrecoverable daemon errors.
func resetStationAgent() {
	agentMu.Lock()
	defer agentMu.Unlock()
	agentOnce = sync.Once{}
	agentSing = nil
	agentErr = nil
}

// ─── agent lifecycle ──────────────────────────────────────────────────────────

// ensureRunning reads the saved port and verifies the daemon is healthy, or
// starts the daemon if it is missing/stale.
func (a *stationAgent) ensureRunning() error {
	// Install station binary in WSL2 first (no-op if already installed).
	if err := a.ensureWSLBinary(); err != nil {
		return fmt.Errorf("vessel WSL2 binary: %w", err)
	}

	// Try reading the port file written by a running daemon.
	if port := a.readPortFile(); port > 0 {
		a.port = port
		a.base = fmt.Sprintf("http://127.0.0.1:%d", port)
		if a.healthy() {
			return a.loadToken()
		}
	}
	if err := a.startDaemon(); err != nil {
		return err
	}
	return a.loadToken()
}

// loadToken reads the daemon's bearer token. The file is root-only inside
// WSL2; every TCP request except /health must carry it.
func (a *stationAgent) loadToken() error {
	out, err := agentWSLRunRoot(a.distro, "cat "+stationAgentTokenFile+" 2>/dev/null")
	if err != nil {
		return fmt.Errorf("read station daemon token: %w", err)
	}
	a.setToken(strings.TrimSpace(out))
	if a.getToken() == "" {
		// A daemon from an older release has no token; it is restarted so the
		// API is never left unauthenticated.
		return fmt.Errorf("station daemon has no API token (upgrade and restart the daemon)")
	}
	return nil
}

func (a *stationAgent) refreshToken() { _ = a.loadToken() }

// ensureWSLBinary calls vessel.exe wsl-ensure to install/verify the Linux
// binary inside WSL2 without duplicating wslEnsureVessel logic here.
func (a *stationAgent) ensureWSLBinary() error {
	bin, err := ensureVesselBinary()
	if err != nil {
		return err
	}
	cmd := exec.Command(bin, "wsl-ensure")
	setCmdHideWindow(cmd)
	out, err := runCommandCaptured(cmd)
	if err != nil {
		return fmt.Errorf("%v (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// readPortFile reads the daemon port from /tmp/relay-station-agent.port inside WSL2.
func (a *stationAgent) readPortFile() int {
	out, err := agentWSLRun(a.distro, "cat "+stationAgentPortFile+" 2>/dev/null")
	if err != nil {
		return 0
	}
	port, _ := strconv.Atoi(strings.TrimSpace(out))
	return port
}

// startDaemon launches vessel daemon inside WSL2 and waits for /health.
func (a *stationAgent) startDaemon() error {
	// Remove stale port file so we can detect when the new daemon writes its port.
	_, _ = agentWSLRunRoot(a.distro, "rm -f "+stationAgentPortFile)

	// Must run as root: daemon calls chroot + CLONE_NEWNS for each build step,
	// both of which require CAP_SYS_ADMIN.
	launchCmd := fmt.Sprintf(
		"nohup %s daemon --port-file=%s >> /tmp/relay-station-agent.log 2>&1 &",
		wslStationBin, stationAgentPortFile,
	)
	if _, err := agentWSLRunRoot(a.distro, launchCmd); err != nil {
		return fmt.Errorf("launch vessel daemon in WSL2: %w", err)
	}

	deadline := time.Now().Add(stationAgentStartupMax)
	for time.Now().Before(deadline) {
		if port := a.readPortFile(); port > 0 {
			a.port = port
			a.base = fmt.Sprintf("http://127.0.0.1:%d", port)
			if a.healthy() {
				return nil
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("vessel daemon did not become healthy within %s", stationAgentStartupMax)
}

// ─── helpers ──────────────────────────────────────────────────────────────────

// agentWSLRun executes a short shell command inside the WSL2 distro as the
// default user.
func agentWSLRun(distro, cmd string) (string, error) {
	return agentWSLRunAs(distro, "", cmd)
}

// agentWSLRunRoot executes a short shell command inside the WSL2 distro as
// root (uid=0).  Required for operations that need CAP_SYS_ADMIN: daemon
// launch (chroot/unshare), bridge networking, etc.
func agentWSLRunRoot(distro, cmd string) (string, error) {
	return agentWSLRunAs(distro, "root", cmd)
}

// agentWSLRunAs is the underlying helper.  user="" uses the WSL default user.
func agentWSLRunAs(distro, user, cmd string) (string, error) {
	args := []string{"-d", distro}
	if user != "" {
		args = append(args, "-u", user)
	}
	args = append(args, "-e", "sh", "-c", cmd)
	c := exec.Command("wsl.exe", args...)
	setCmdHideWindow(c)
	out, err := c.Output()
	if err != nil {
		return "", err
	}
	// Strip null bytes that wsl.exe emits on some Windows builds (UTF-16 LE).
	filtered := make([]byte, 0, len(out))
	for _, b := range out {
		if b != 0x00 && b != 0x0D {
			filtered = append(filtered, b)
		}
	}
	return string(filtered), nil
}

// toWSLPath converts a Windows absolute path to its /mnt/X form for WSL2.
// Duplicate of the one in vessel/wsl_windows.go — kept local to avoid a
// shared-package dependency.
func toWSLPath(p string) string {
	if len(p) >= 2 && p[1] == ':' {
		drive := strings.ToLower(string(p[0]))
		rest := strings.ReplaceAll(p[2:], "\\", "/")
		return "/mnt/" + drive + rest
	}
	return strings.ReplaceAll(p, "\\", "/")
}

// wslStationBin is the canonical path of the station binary inside WSL2.
// Matches the constant in station/wsl_windows.go.
const wslStationBin = "/usr/local/bin/station"

// stationAgentHealthy is a convenience wrapper used by the engine detector.
// Returns true if the vessel daemon in the default WSL2 distro responds within
// a short probe timeout.
func stationAgentHealthy() bool {
	a, err := getStationAgent()
	return err == nil && a != nil && a.healthy()
}

// wslAvailableForAgent reports whether WSL2 and a usable distro are present.
// Lightweight check used by the engine auto-selector without full agent init.
func wslAvailableForAgent() bool {
	distro := vesselWSLDistro()
	return distro != "" && distro != "station-linux"
}

// startStationAgentBackground kicks off the agent initialisation in a goroutine
// so relayd can warm the daemon in parallel with other startup work.
func startStationAgentBackground() {
	go func() { _, _ = getStationAgent() }()
}


