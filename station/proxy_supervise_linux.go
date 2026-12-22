package main

import (
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// launchProxy starts a listener for rec and returns once it serves that exact
// route. The caller holds lockProxy. The daemon then restarts the listener if
// it dies, until its record is removed.
func launchProxy(rec *SlotRecord) error {
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable: %w", err)
	}
	rec.PID, rec.Journal, rec.Protocol = 0, "", proxyProtocol
	if err := saveSlotRecord(rec); err != nil {
		return fmt.Errorf("save proxy config: %w", err)
	}
	pid, err := startDetachedProcess(self, []string{proxyMagic, rec.App})
	if err != nil {
		return fmt.Errorf("start proxy: %w", err)
	}
	rec.PID = pid
	if err := saveSlotRecord(rec); err != nil {
		_ = killProcess(pid)
		return fmt.Errorf("save proxy pid: %w", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for notifyProxy(rec, time.Second) != nil {
		if !isProxyProcess(rec) || time.Now().After(deadline) {
			_ = killProcess(pid)
			return fmt.Errorf("proxy did not confirm listener and generation: %s", tailFile(proxyLogPath(rec.App), 3))
		}
		time.Sleep(time.Millisecond)
	}
	superviseProxy(rec.App, pid)
	return nil
}

// superviseProxy restarts the listener on its stored route when it dies. The
// record decides: a stopped or replaced listener is left alone.
func superviseProxy(app string, pid int) {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		fd = -1 // already gone
	}
	go func() {
		started := time.Now()
		if fd >= 0 {
			for !pidfdWait(fd, time.Hour) {
			}
			unix.Close(fd)
		}
		if time.Since(started) < 10*time.Second {
			time.Sleep(time.Second) // do not spin on a listener that keeps dying
		}
		relaunchProxy(app, pid)
	}()
}

// relaunchProxy retries until a listener serves the stored route, or the
// record no longer names the dead process pid.
func relaunchProxy(app string, pid int) {
	for delay := 100 * time.Millisecond; ; delay = min(delay*2, 30*time.Second) {
		again, err := func() (bool, error) {
			unlock, err := lockProxy(app)
			if err != nil {
				return true, err
			}
			defer unlock()
			id := loadProxyIdentity(app)
			if id == nil || id.PID != pid || isProxyProcess(id) {
				return false, nil
			}
			rec := loadSlotRecord(app)
			if rec == nil {
				return false, fmt.Errorf("stored route is unreadable; start the proxy again")
			}
			if err = launchProxy(rec); err != nil {
				if id = loadProxyIdentity(app); id != nil {
					pid = id.PID // what the failed attempt left on record
				}
			}
			return err != nil, err
		}()
		if err != nil {
			daemonLog("proxy %s: restart: %v", app, err)
		}
		if !again {
			return
		}
		time.Sleep(delay)
	}
}

// stopProxyListener removes the record before the process: a supervised
// listener without a record stays down.
func stopProxyListener(app string) error {
	unlock, err := lockProxy(app)
	if err != nil {
		return err
	}
	defer unlock()
	rec := loadProxyIdentity(app)
	if rec == nil {
		return nil
	}
	if err := os.RemoveAll(proxyDir(app)); err != nil {
		return err
	}
	if isProxyProcess(rec) {
		_ = killProcess(rec.PID)
	}
	return os.RemoveAll(proxyDir(app)) // files the listener wrote meanwhile
}
