//go:build windows || linux

package main

import "runtime"

// Dashboard polling must never launch WSL or block behind its initialization.
func stationMonitorClient() *stationAgent {
	if runtime.GOOS == "linux" {
		a, _ := getStationAgent()
		return a
	}
	if !agentMu.TryLock() {
		return nil
	}
	defer agentMu.Unlock()
	return agentSing
}
