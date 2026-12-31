package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// buildCacheMounts keeps the RUN --mount=type=cache directories of one
// application between builds, as Docker does. They live next to the build
// layers and share their disk budget, power-loss check and pruning.
//
// A build owns a cache until it ends. A second build of the same application
// at that moment gets an empty private one instead of waiting.
type buildCacheMounts struct {
	scope   string // absolute build context: caches are never shared between applications
	private string // removed with the build
	dirs    map[string]string
	held    []heldCache
}

type heldCache struct {
	root string
	lock *os.File
}

type buildMountsContextKey struct{}

func newBuildCacheMounts(contextDir, private string) *buildCacheMounts {
	c := &buildCacheMounts{private: private, dirs: map[string]string{}}
	if scope, err := filepath.Abs(contextDir); err == nil && buildLayerBudget() > 0 {
		c.scope = scope
	}
	return c
}

// dir returns the host directory for a cache name. Every RUN of a build that
// uses the name sees the same files.
func (c *buildCacheMounts) dir(name string) (string, error) {
	if dir := c.dirs[name]; dir != "" {
		return dir, nil
	}
	key := hashStrings("cache-mount-v1", c.scope, name)[:32]
	dir := ""
	if c.scope != "" {
		dir = c.acquire(filepath.Join(buildLayersDir(), "mount-"+key))
	}
	if dir == "" {
		dir = filepath.Join(c.private, "mount-"+key)
		if err := os.MkdirAll(dir, 0755); err != nil {
			return "", err
		}
	}
	c.dirs[name] = dir
	return dir, nil
}

// acquire returns "" when the cache is in use or cannot be written. The caller
// holds the layer lock, so nothing is pruned meanwhile.
func (c *buildCacheMounts) acquire(root string) string {
	if os.MkdirAll(root, 0700) != nil {
		return ""
	}
	lock, err := os.OpenFile(filepath.Join(root, ".lock"), os.O_CREATE|os.O_RDWR|unix.O_CLOEXEC, 0600)
	if err != nil {
		return ""
	}
	if unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		lock.Close()
		return ""
	}
	dir := filepath.Join(root, "fs")
	if loadBuildLayer(root) == nil {
		_ = os.RemoveAll(dir)
	}
	// Without this file the directory counts as abandoned. It returns when the
	// build ends, so a crash in between never leaves a half-written cache.
	if err := os.Remove(filepath.Join(root, "layer.json")); (err != nil && !os.IsNotExist(err)) || os.MkdirAll(dir, 0755) != nil {
		lock.Close()
		return ""
	}
	c.held = append(c.held, heldCache{root, lock})
	return dir
}

// Close hands the caches to the next build. A failed build keeps them too:
// downloads and compiled files stay valid, and tools check their own caches.
func (c *buildCacheMounts) Close() {
	for _, h := range c.held {
		fs := filepath.Join(h.root, "fs")
		if entries, err := os.ReadDir(fs); err != nil || len(entries) == 0 {
			_ = os.RemoveAll(h.root)
			h.lock.Close()
			continue
		}
		// Changing the times restarts the wait before the files count as stored.
		now := time.Now()
		_ = os.Chtimes(fs, now, now)
		if data, err := json.Marshal(buildLayer{ID: randID(), Boot: bootID(), Bytes: treeBytes(fs)}); err == nil {
			_ = atomicWriteFile(filepath.Join(h.root, "layer.json"), data, 0600)
		}
		h.lock.Close()
	}
	c.held = nil
}
