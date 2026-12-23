package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestGoCacheScope(t *testing.T) {
	t.Setenv("STATION_STATE_DIR", t.TempDir())
	t.Setenv("STATION_BUILD_CACHE_MB", "100")
	src := t.TempDir()
	m := emptyBuildManifest()
	ins := DFInstruction{Kind: DFRun, Shell: "CGO_ENABLED=0 /usr/local/go/bin/go build -trimpath -o /out/app ./cmd"}
	key := func(dir, parent string) string {
		stage := DFStage{Instructions: []DFInstruction{{Kind: DFCopy, Srcs: []string{"."}}, ins}}
		k, _ := withGoBuildCache(context.Background(), stage, dir, parent, m).Value(goCacheKey{}).(string)
		return k
	}
	first := key(src, "base")
	if first == "" || first != key(src, "base") || first == key(t.TempDir(), "base") || first == key(src, "other") {
		t.Fatal("cache scope must be stable and private to the project and parent")
	}
	ins.Shell = `/bin/sh -c 'if [ -n "${RELAY_BUILD_ENV_B64:-}" ]; then true; fi; exec /bin/sh -c '"'"'go build .'"'"''`
	if key(src, "base") == "" {
		t.Fatal("missed Relay build environment wrapper")
	}
	for _, cmd := range []string{"go mod download", "go build && echo done", "GOCACHE=/custom go build", "echo go build", "go build $(echo .)"} {
		ins.Shell = cmd
		if key(src, "base") != "" {
			t.Errorf("unexpected cache for %q", cmd)
		}
	}
	ins.Shell = "go build ."
	if k := key(src, "base"); k == "" || k == first {
		t.Fatal("changed build command must have its own cache")
	}
	m.Env["GOCACHE"] = "/custom"
	if key(src, "base") != "" {
		t.Fatal("explicit cache overridden")
	}
	delete(m.Env, "GOCACHE")
	t.Setenv("STATION_BUILD_CACHE_MB", "0")
	if key(src, "base") != "" {
		t.Fatal("zero budget")
	}
}

func TestIntegrationGoCacheIsolation(t *testing.T) {
	itSetup(t)
	release, err := holdBuildLayers()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	dir := buildLayerDir("test-go", randID())
	open := func() (string, func(bool)) {
		t.Helper()
		rec := &ContainerRecord{Dir: t.TempDir()}
		finish := mountGoCache(dir, rec, io.Discard)
		if finish == nil {
			t.Fatal("cache unavailable")
		}
		src, _, _, _ := parseVolumeSpec(rec.Volumes[0])
		return filepath.Join(src, "README"), finish
	}
	write := func(file, data string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	file, finish := open()
	write(file, "failed")
	finish(false)
	if loadBuildLayer(dir) != nil {
		t.Fatal("failed build published cache")
	}
	file, finish = open()
	write(file, "original")
	finish(true)
	a, closeA := open()
	defer closeA(true)
	b, closeB := open()
	defer closeB(false)
	write(a, "changed")
	for _, path := range []string{b, filepath.Join(dir, "fs", "README")} {
		if data, err := os.ReadFile(path); err != nil || string(data) != "original" {
			t.Fatalf("shared writes: %q %v", data, err)
		}
	}
}

// Exercise the actual RUN mount with an Alpine shell standing in for Go.
// A source edit must run the compiler again and retain only the seed.
func TestIntegrationGoBuildEdit(t *testing.T) {
	itSetup(t)
	t.Setenv("STATION_BUILD_NETWORK", "none")
	const image = "layers.invalid/compiler:1"
	layerImage(t, image)
	compiler := filepath.Join(ociRootfsDir(image), "usr", "bin", "go")
	if err := os.WriteFile(compiler, []byte(`#!/bin/sh
set -eu
dir=/root/.cache/go-build
mkdir -p "$dir"
if [ -f "$dir/README" ]; then
    cat "$dir/README" > /result
else
    echo cold > /result
fi
cat /source >> /result
cat /source > "$dir/README"
`), 0755); err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	df := filepath.Join(src, "Dockerfile")
	recipe := "FROM " + image + ` AS compile
COPY source /source
RUN go build .
FROM scratch
COPY --from=compile /result /result
`
	if err := os.WriteFile(df, []byte(recipe), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ edit, want string }{{"first", "cold\nfirst"}, {"second", "firstsecond"}, {"third", "firstthird"}} {
		if err := os.WriteFile(filepath.Join(src, "source"), []byte(tc.edit), 0600); err != nil {
			t.Fatal(err)
		}
		out := t.TempDir()
		if _, err := BuildDockerfile(t.Context(), df, src, out, t.Logf, io.Discard); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(filepath.Join(out, "result")); err != nil || string(data) != tc.want {
			t.Fatalf("got %q (%v), want %q", data, err, tc.want)
		}
	}
}
