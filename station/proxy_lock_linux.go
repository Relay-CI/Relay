package main

import (
	"fmt"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
)

// Serialize read-modify-publish through acknowledgement, including CLI writers.
// Keep lock files outside the removable per-application directory.
func lockProxy(app string) (func(), error) {
	if !validProxyApp(app) {
		return nil, fmt.Errorf("invalid proxy app")
	}
	base := filepath.Join(stateBaseDir(), "proxy-locks")
	if err := os.MkdirAll(base, 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(base, app), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}
