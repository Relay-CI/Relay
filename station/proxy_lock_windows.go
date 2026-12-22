package main

import (
	"fmt"
	"golang.org/x/sys/windows"
	"os"
	"path/filepath"
)

func lockProxy(app string) (func(), error) {
	if !validProxyApp(app) {
		return nil, fmt.Errorf("invalid proxy app")
	}
	base := filepath.Join(stateBaseDir(), "proxy-locks")
	if err := os.MkdirAll(base, 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(base, app), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &windows.Overlapped{}); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}
