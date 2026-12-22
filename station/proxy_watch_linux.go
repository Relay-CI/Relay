package main

import (
	"syscall"
	"time"
)

// The proxy owns this watch until process exit. Watch the directory because
// updates replace the configuration inode by rename.
func proxyChangeWaiter(app string) func() {
	fallback := func() { time.Sleep(500 * time.Millisecond) }
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC)
	if err != nil {
		return fallback
	}
	if _, err = syscall.InotifyAddWatch(fd, proxyDir(app), syscall.IN_MOVED_TO|syscall.IN_DELETE|syscall.IN_DELETE_SELF); err != nil {
		syscall.Close(fd)
		return fallback
	}
	return func() {
		var buf [4096]byte
		if _, err := syscall.Read(fd, buf[:]); err != nil {
			fallback()
		}
	}
}
