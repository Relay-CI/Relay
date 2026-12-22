//go:build !linux

package main

import "context"

// Windows starts its WSL daemon lazily in getStationAgent.
func ensureStationReady(context.Context, func(string, ...any)) error { return nil }
