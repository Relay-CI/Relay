package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Only lifecycle operations start Station. Read-only probes and Docker lanes
// must not create a daemon or trigger storage migration.
var stationStartLock = make(chan struct{}, 1)

func ensureStationReady(ctx context.Context, logf func(string, ...any)) error {
	if os.Getenv("RELAY_STATION_DAEMON") == "0" {
		return fmt.Errorf("Station is disabled by RELAY_STATION_DAEMON=0")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	select {
	case stationStartLock <- struct{}{}:
		defer func() { <-stationStartLock }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if stationAgentHealthy() {
		warnOldStationDaemon(logf)
		return nil
	}
	// A read-only probe can have cached a miss just before the socket appeared.
	resetStationAgent()
	if stationAgentHealthy() {
		return nil
	}
	sock := stationSocketPath()
	if os.Geteuid() != 0 && sock == "/run/station/station.sock" {
		return fmt.Errorf("Station needs relayd to run as root, and this relayd does not; on the server run: sudo relayd service enable-station (or choose Docker in the lane's settings)")
	}
	if sock != "/run/station/station.sock" {
		return fmt.Errorf("cannot reach Station at %s; check the external daemon and socket permissions", sock)
	}
	if logf != nil {
		logf("[station] starting daemon and checking storage")
	}
	if err := startLinuxStation(ctx); err != nil {
		return err
	}
	return waitStationReady(ctx, sock, logf)
}

// The daemon keeps running when relayd is updated, so an old one can lack fixes.
func warnOldStationDaemon(logf func(string, ...any)) {
	if a, err := getStationAgent(); logf != nil && err == nil && a != nil && a.outdated.Load() {
		logf("[station] the running Station daemon is from an older release; to update it, which briefly interrupts Station apps, run: sudo systemctl stop station && sudo systemctl restart relayd")
	}
}

func waitStationReady(ctx context.Context, sock string, logf func(string, ...any)) error {
	poll := time.NewTicker(500 * time.Millisecond)
	defer poll.Stop()
	progress := time.NewTicker(10 * time.Second)
	defer progress.Stop()
	for {
		resetStationAgent()
		if stationAgentHealthy() {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for Station at %s: %w (check journalctl -u station for storage migration or startup errors)", sock, ctx.Err())
		case <-progress.C:
			if sock == "/run/station/station.sock" {
				status, _ := exec.CommandContext(ctx, "systemctl", "show", "station.service", "-p", "ActiveState", "-p", "ExecMainStatus").Output()
				if strings.Contains(string(status), "ExecMainStatus=203\n") {
					return fmt.Errorf("systemd cannot execute Station (203/EXEC); check station.service ExecStart against the installed Station path")
				}
				if strings.Contains(string(status), "ActiveState=failed\n") {
					return fmt.Errorf("station.service failed before opening %s; check journalctl -u station", sock)
				}
			}
			if logf != nil {
				logf("[station] waiting for daemon readiness; initial storage migration may take several minutes")
			}
		case <-poll.C:
		}
	}
}

func startLinuxStation(ctx context.Context) error {
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		return fmt.Errorf("Station socket unavailable and systemd is absent; run station daemon under the host supervisor")
	}
	state, err := exec.CommandContext(ctx, "systemctl", "show", "--property=LoadState", "--value", "station.service").Output()
	if err != nil && len(state) == 0 {
		return fmt.Errorf("inspect station.service: %w", err)
	}
	var cmd *exec.Cmd
	switch strings.TrimSpace(string(state)) {
	case "loaded":
		cmd = exec.CommandContext(ctx, "systemctl", "start", "--no-block", "station.service")
	case "not-found":
		bin, err := ensurestationBinary()
		if err != nil {
			return err
		}
		cmd = exec.CommandContext(ctx, "systemd-run", stationUnitArgs(bin)...)
	default:
		return fmt.Errorf("cannot start station.service (load state %s)", strings.TrimSpace(string(state)))
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("start station.service: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// A transient service survives relayd restarts and uses the installed binary
// without writing a second, potentially stale path into /etc/systemd/system.
func stationUnitArgs(bin string) []string {
	args := []string{
		"--unit=station.service", "--collect", "--service-type=exec",
		"--property=Delegate=yes", "--property=Restart=on-failure",
		// Apps and their proxies outlive the daemon, which adopts them again.
		"--property=RestartSec=3", "--property=KillMode=process", "--setenv=STATION_TCP=0",
	}
	for _, key := range []string{"STATION_STATE_DIR", "STATION_RUN_DIR", "STATION_CGROUP_PARENT", "STATION_EGRESS", "STATION_FORWARD", "STATION_PROXY_BIND", "STATION_BUILD_NETWORK"} {
		if v := os.Getenv(key); v != "" {
			args = append(args, "--setenv="+key+"="+v)
		}
	}
	return append(args, "--", bin, "daemon")
}
