//go:build !windows && !linux

package main

func stationMonitorClient() *stationAgent { return nil }
