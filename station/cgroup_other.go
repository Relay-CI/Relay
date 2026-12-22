//go:build !linux

package main

import "path/filepath"

func runBaseDir() string { return filepath.Join(stateBaseDir(), "run") }

func releaseContainerCgroup(*ContainerRecord) {}
