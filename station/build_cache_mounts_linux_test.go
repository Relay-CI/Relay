package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBuildCacheMountsPersist(t *testing.T) {
	t.Setenv("STATION_STATE_DIR", t.TempDir())
	t.Setenv("STATION_BUILD_CACHE_MB", "100")
	app, other := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(buildLayersDir(), 0700); err != nil {
		t.Fatal(err)
	}
	open := func(ctx string) (*buildCacheMounts, string) {
		t.Helper()
		c := newBuildCacheMounts(ctx, t.TempDir())
		dir, err := c.dir("/root/.npm")
		if err != nil {
			t.Fatal(err)
		}
		if again, _ := c.dir("/root/.npm"); again != dir {
			t.Fatal("a build must see one directory per cache")
		}
		return c, dir
	}
	has := func(dir string) bool { _, err := os.Stat(filepath.Join(dir, "pkg")); return err == nil }

	first, dir := open(app)
	if err := os.WriteFile(filepath.Join(dir, "pkg"), []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	parallel, private := open(app)
	if private == dir || has(private) {
		t.Fatal("two builds share a cache")
	}
	parallel.Close()
	first.Close()

	pruneBuildLayers(buildLayerBudget())
	second, dir := open(app)
	if !has(dir) {
		t.Fatal("cache lost between builds")
	}
	stranger, strange := open(other)
	if has(strange) {
		t.Fatal("cache shared between applications")
	}
	stranger.Close()

	// The process dies here: the cache may be half written.
	for _, h := range second.held {
		h.lock.Close()
	}
	third, dir := open(app)
	if has(dir) {
		t.Fatal("reused the cache of a crashed build")
	}
	if err := os.WriteFile(filepath.Join(dir, "pkg"), []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	third.Close()

	pruneBuildLayers(0)
	if left, _ := filepath.Glob(filepath.Join(buildLayersDir(), "mount-*")); len(left) != 0 {
		t.Fatal("not pruned", left)
	}
	t.Setenv("STATION_BUILD_CACHE_MB", "0")
	off, dir := open(app)
	defer off.Close()
	if filepath.Dir(filepath.Dir(dir)) == buildLayersDir() {
		t.Fatal("kept a cache although caching is off")
	}
}
