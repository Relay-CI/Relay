package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type goCacheKey struct{}

// Match a single Go build, including Relay's shell-quoted build-env wrapper.
// Leave explicit mounts, user cache settings and compound commands alone.
var goBuildCommand = regexp.MustCompile(`^([A-Z_][A-Z_0-9]*=[-a-zA-Z0-9_./]+[ \t]+)*(/usr/local/go/bin/)?go[ \t]+build([ \t]+[^;&|<>\n]+)?$`)

func withGoBuildCache(ctx context.Context, stage DFStage, dir, parent string, m *BuildManifest) context.Context {
	ins := stage.Instructions[len(stage.Instructions)-1]
	if len(ins.RunMounts) != 0 || m.User != "" || m.Env["GOCACHE"] != "" || m.Env["XDG_CACHE_HOME"] != "" {
		return ctx
	}
	if home := m.Env["HOME"]; home != "" && home != "/root" {
		return ctx
	}
	cmd := strings.TrimSpace(ins.Shell)
	if strings.HasPrefix(cmd, "/bin/sh -c 'if [ -n \"${RELAY_BUILD_ENV_B64:-}\"") {
		_, cmd, _ = strings.Cut(cmd, "; exec /bin/sh -c ")
		cmd = strings.Trim(cmd, "'\"")
	}
	if !goBuildCommand.MatchString(cmd) || strings.ContainsAny(cmd, "$\x60") || buildLayerBudget() == 0 {
		return ctx
	}
	for _, name := range []string{"GOCACHE=", "HOME=", "XDG_CACHE_HOME="} {
		if strings.Contains(cmd, name) {
			return ctx
		}
	}
	scope, err := filepath.Abs(dir)
	if err != nil {
		return ctx
	}
	// Include instructions (including ARG defaults), but let Go key packages
	// by source content. A new base or dependency layer gets a fresh seed.
	recipe, err := json.Marshal(stage)
	if err != nil {
		return ctx
	}
	key := hashStrings("go-cache-v1", scope, os.Getenv("STATION_BUILD_NETWORK"), string(recipe))
	return context.WithValue(ctx, goCacheKey{}, buildLayerDir(key, parent))
}

// Seed the compiler once. Subsequent builds get private copy-on-write views,
// so a failed or concurrent build can never modify another build's cache.
// The normal layer lock, reboot checks and disk budget cover the seed too.
func mountGoCache(dir string, rec *ContainerRecord, logw io.Writer) func(bool) {
	const target = "/root/.cache/go-build"
	root, err := os.OpenRoot(rec.Dir)
	if err != nil {
		return nil
	}
	defer root.Close()
	if _, err := root.Lstat(strings.TrimPrefix(target, "/")); !os.IsNotExist(err) {
		return nil
	}
	if loadBuildLayer(dir) != nil {
		overlay, err := newBuildOverlay([]string{filepath.Join(dir, "fs")}, "")
		if err != nil {
			return nil
		}
		now := time.Now()
		_ = os.Chtimes(filepath.Join(dir, "layer.json"), now, now)
		rec.Volumes = append(rec.Volumes, overlay.merged+":"+target)
		if logw != nil {
			_, _ = io.WriteString(logw, "[build] reusing Go compiler cache\n")
		}
		return func(bool) { overlay.Close() }
	}
	staged, err := os.MkdirTemp(buildLayersDir(), ".go-")
	if err != nil {
		return nil
	}
	cache := filepath.Join(staged, "fs")
	if err := os.Mkdir(cache, 0700); err != nil {
		_ = os.RemoveAll(staged)
		return nil
	}
	rec.Volumes = append(rec.Volumes, cache+":"+target)
	return func(success bool) {
		defer os.RemoveAll(staged)
		if !success {
			return
		}
		// Go writes README when it initializes its cache. A wrapper may
		// have redirected GOCACHE elsewhere, leaving the mount unused.
		if info, err := os.Lstat(filepath.Join(cache, "README")); err == nil && info.Mode().IsRegular() {
			_, _ = publishBuildLayer(staged, dir)
		}
	}
}
