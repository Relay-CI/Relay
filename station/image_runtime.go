package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func emptyBuildManifest() *BuildManifest {
	return &BuildManifest{Env: map[string]string{}}
}

func resolveImageRootfs(image string) (rootfs string, manifest *BuildManifest, err error) {
	image = strings.TrimSpace(image)
	if image == "" {
		return "", nil, fmt.Errorf("image name required")
	}

	if strings.ContainsAny(image, "\\\x00") || strings.HasPrefix(image, "/") {
		return "", nil, fmt.Errorf("invalid image name")
	}
	for _, part := range strings.Split(image, "/") {
		if part == "." || part == ".." || part == "" {
			return "", nil, fmt.Errorf("invalid image path")
		}
	}
	if validSnapshotName(image) {
		snapshot, statErr := snapshotDirectory(image)
		if statErr == nil {
			info, err := os.Lstat(filepath.Join(snapshot, "station-manifest.json"))
			if os.IsNotExist(err) {
				return snapshot, emptyBuildManifest(), nil
			}
			if err != nil || !info.Mode().IsRegular() {
				return "", nil, fmt.Errorf("invalid snapshot manifest")
			}
			manifest, err = loadManifest(snapshot)
			return snapshot, manifest, err
		}
		if !os.IsNotExist(statErr) {
			return "", nil, statErr
		}
	}
	rootfs, manifest, err = PullImage(image, func(string, ...any) {})
	if err != nil {
		return "", nil, err
	}
	if manifest == nil {
		manifest = emptyBuildManifest()
	}
	return rootfs, manifest, nil
}

func loadImageManifest(image string) (*BuildManifest, error) {
	_, manifest, err := resolveImageRootfs(image)
	if err != nil {
		return nil, err
	}
	if manifest == nil {
		manifest = emptyBuildManifest()
	}
	return manifest, nil
}
