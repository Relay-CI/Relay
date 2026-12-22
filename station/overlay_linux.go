//go:build linux

package main

// Image root filesystems.
//
// For a container started from a snapshot, Station uses overlayfs:
//
//	lowerdir = the snapshot (read-only, shared by every container of the image)
//	upperdir = <state>/overlays/<id>/upper (this container's writes)
//	workdir  = <state>/overlays/<id>/work
//	merged   = <state>/overlays/<id>/merged
//
// The overlay is mounted by container init inside the container's own mount
// namespace (spawn_linux.go), not on the host. The host side only creates
// three empty directories here. When the container's last process exits, the
// kernel tears the mount down with the namespace, so a crashed daemon cannot
// leak mounts, and stopping a container needs no unmount syscall.
//
// When overlayfs is unavailable, Station falls back to a hard-link copy
// (cache.go).

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

func overlayBasePath(containerID string) string {
	return filepath.Join(runBaseDir(), "overlays", containerID)
}

// prepareImageRootfs returns the rootfs directory for the container.
func prepareImageRootfs(snapshotName, containerID string) (rootfsDir string, isOverlay bool, err error) {
	tr := newTracer("rootfs " + containerID)
	if _, err := imageLowerDir(snapshotName); err != nil {
		return "", false, err
	}
	tr.mark("lower")
	if overlaySupported() {
		tr.mark("probe")
		base := overlayBasePath(containerID)
		_ = os.RemoveAll(base)
		tr.mark("removeall")
		defer tr.mark("mkdirs")
		for _, d := range []string{"merged", "upper", "work"} {
			if err := os.MkdirAll(filepath.Join(base, d), 0755); err != nil {
				_ = os.RemoveAll(base)
				return "", false, fmt.Errorf("overlay dir setup: %w", err)
			}
		}
		return filepath.Join(base, "merged"), true, nil
	}
	wd, err := prepareImageWorkdir(snapshotName, containerID)
	return wd, false, err
}

var (
	lowerMu    sync.Mutex
	lowerCache = map[string]string{}
)

// imageLowerDir resolves (pulling if needed) the read-only lower layer of an
// image. The resolution is cached; a snapshot path is validated on each use
// with a single stat so a deleted snapshot is noticed.
func imageLowerDir(image string) (string, error) {
	lowerMu.Lock()
	cached, ok := lowerCache[image]
	lowerMu.Unlock()
	if ok {
		if _, err := os.Stat(cached); err == nil {
			return cached, nil
		}
	}
	dir, _, err := resolveImageRootfs(image)
	if err != nil {
		return "", err
	}
	lowerMu.Lock()
	lowerCache[image] = dir
	lowerMu.Unlock()
	return dir, nil
}

// releaseImageRootfs removes the container's writable layer. Mounts created
// by the previous implementation on the host are detached first.
func releaseImageRootfs(rec *ContainerRecord) {
	if rec.OverlayActive && rec.WorkDir != "" {
		_ = syscall.Unmount(filepath.Join(rec.WorkDir, "merged"), syscall.MNT_DETACH)
	}
	if rec.WorkDir != "" {
		_ = os.RemoveAll(rec.WorkDir)
	}
}

func imageWorkPath(containerID string, isOverlay bool) string {
	if isOverlay {
		return overlayBasePath(containerID)
	}
	return workdirPath(containerID)
}
