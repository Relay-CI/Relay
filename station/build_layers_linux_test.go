package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// layerImage makes the test alpine image available as a pulled image.
func layerImage(t *testing.T, name string) {
	t.Helper()
	root := ociRootfsDir(name)
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}
	if err := copyTree(snapshotPath("alpine"), root, false); err != nil {
		t.Fatal(err)
	}
	if err := saveManifest(root, emptyBuildManifest()); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationBuildLayers(t *testing.T) {
	itSetup(t)
	t.Setenv("STATION_BUILD_NETWORK", "none")
	const image = "layers.invalid/base:1"
	layerImage(t, image)
	src := t.TempDir()
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(src, name), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	const uuid = "/proc/sys/kernel/random/uuid"
	write("lock", "dependencies 1")
	write("code", "code 1")
	// Three stages on top of each other, deleted files, files replaced by a
	// directory, and settings that only exist in the manifest.
	write("Dockerfile", `FROM `+image+` AS deps
WORKDIR /app
COPY lock .
ENV KIND=installed
RUN cat `+uuid+` > deps; echo $KIND > kind; echo x > gone; echo x > swap; rm /etc/motd
FROM deps AS build
COPY code .
RUN set -e; test $KIND = installed; rm gone swap; mkdir swap; echo dir > swap/file; cat code > built; cat `+uuid+` > build
FROM build AS check
RUN set -e; test ! -e gone; test -f swap/file; test ! -e /etc/motd; cat `+uuid+` > check
FROM `+image+`
COPY --from=check /app /app
RUN cat `+uuid+` > /final
CMD ["serve"]
`)
	build := func() map[string]string {
		t.Helper()
		out := t.TempDir()
		var logs bytes.Buffer
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		m, err := BuildDockerfile(ctx, filepath.Join(src, "Dockerfile"), src, out, t.Logf, &logs)
		if err != nil {
			t.Fatalf("%v: %s", err, logs.String())
		}
		if len(m.Cmd) != 1 || m.Cmd[0] != "serve" {
			t.Fatalf("manifest %+v", m)
		}
		got := map[string]string{}
		for _, name := range []string{"app/deps", "app/kind", "app/built", "app/build", "app/check", "app/swap/file", "final"} {
			data, err := os.ReadFile(filepath.Join(out, name))
			if err != nil {
				t.Fatal(err)
			}
			got[name] = strings.TrimSpace(string(data))
		}
		if _, err := os.Lstat(filepath.Join(out, "app/gone")); !os.IsNotExist(err) {
			t.Fatal("deleted file came back")
		}
		if left, _ := os.ReadDir(filepath.Join(stateBaseDir(), "build-overlays")); len(left) != 0 {
			t.Fatalf("%d build mounts left", len(left))
		}
		return got
	}
	expect := func(what string, before, after map[string]string, changed ...string) {
		t.Helper()
		want := map[string]bool{}
		for _, name := range changed {
			want[name] = true
		}
		for name := range before {
			if (before[name] != after[name]) != want[name] {
				t.Errorf("%s: %s was %q, is %q", what, name, before[name], after[name])
			}
		}
	}
	first := build()
	if first["app/kind"] != "installed" || first["app/built"] != "code 1" {
		t.Fatal(first)
	}
	expect("same input", first, build())

	write("code", "code 2")
	second := build()
	expect("changed code", first, second, "app/built", "app/build", "app/check", "final")

	write("lock", "dependencies 2")
	third := build()
	expect("changed dependencies", second, third, "app/deps", "app/build", "app/check", "final")

	// The same name with new content is another base.
	layerImage(t, image)
	fourth := build()
	expect("new base image", third, fourth, "app/deps", "app/build", "app/check", "final")

	// Layers of the last boot that may not have reached the disk are not used.
	metas, _ := filepath.Glob(filepath.Join(buildLayersDir(), "*", "layer.json"))
	if len(metas) == 0 {
		t.Fatal("no layers")
	}
	for _, name := range metas {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, bytes.ReplaceAll(data, []byte(bootID()), []byte("another-boot")), 0600); err != nil {
			t.Fatal(err)
		}
	}
	expect("after a reboot", fourth, build(), "app/deps", "app/build", "app/check", "final")

	// Pruning spares layers of a running build and otherwise keeps the budget.
	release, err := holdBuildLayers()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("STATION_BUILD_CACHE_MB", "0")
	build()
	if left, _ := filepath.Glob(filepath.Join(buildLayersDir(), "*", "layer.json")); len(left) == 0 {
		t.Fatal("pruned layers another build holds")
	}
	release()
	if left, _ := filepath.Glob(filepath.Join(buildLayersDir(), "*", "layer.json")); len(left) != 0 {
		t.Fatalf("%d layers over the budget", len(left))
	}
}

func TestFinalStageSkipsOnlyTailHashes(t *testing.T) {
	src := t.TempDir()
	file := filepath.Join(src, "asset")
	if err := os.WriteFile(file, []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	cp := DFInstruction{Kind: DFCopy, Srcs: []string{"asset"}, Dest: "/asset"}
	stage := DFStage{Instructions: []DFInstruction{cp, {Kind: DFRun, Shell: "true"}, cp}}
	final := instructionKeys(stage, src, nil, true)
	intermediate := instructionKeys(stage, src, nil, false)
	if final[1] == "" || final[1] != intermediate[1] || final[2] != "" || intermediate[2] == "" {
		t.Fatalf("unexpected keys %q %q", final, intermediate)
	}
	if err := os.WriteFile(file, []byte("second"), 0600); err != nil {
		t.Fatal(err)
	}
	if instructionKeys(stage, src, nil, true)[1] == final[1] {
		t.Fatal("ignored input before RUN")
	}
	if instructionKeys(DFStage{Instructions: []DFInstruction{cp}}, src, nil, true)[0] != "" {
		t.Fatal("hashed COPY-only output")
	}
}
