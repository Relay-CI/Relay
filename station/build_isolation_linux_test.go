package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBuildIsolationCopyAndHash(t *testing.T) {
	src, dst, outside := t.TempDir(), t.TempDir(), t.TempDir()
	for _, dir := range []string{src, dst} {
		if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "protected"), []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "fixture"), []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../protected", "link/protected", "link/*"} {
		if err := copyPaths(src, []string{name}, dst, "/target", "/target", true); err == nil {
			t.Fatal("unconfined COPY", name)
		}
		if err := hashFilesForCache(sha256.New(), src, []string{name}, true); err == nil {
			t.Fatal("unconfined cache hash", name)
		}
	}
	if err := copyPaths(src, []string{"fixture"}, dst, "/link/protected", "/link/protected", true); err == nil {
		t.Fatal("COPY escaped destination")
	}
	m := emptyBuildManifest()
	if _, err := execInstruction(context.Background(), DFInstruction{Kind: DFWorkdir, Path: "/link/subdir"}, dst, "/", m, nil, src, io.Discard); err == nil {
		t.Fatal("WORKDIR escaped stage")
	}
	if data, err := os.ReadFile(filepath.Join(outside, "protected")); err != nil || string(data) != "unchanged" {
		t.Fatal("external file changed")
	}
	if err := copyPaths(src, []string{"link"}, dst, "/preserved", "/preserved", true); err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(filepath.Join(dst, "preserved")); err != nil || target != outside {
		t.Fatal("symlink was dereferenced")
	}
}

func TestIntegrationBuildIsolation(t *testing.T) {
	itSetup(t)
	t.Setenv("HTTPS_PROXY", "private-host-only")
	t.Setenv("STATION_BUILD_NETWORK", "none")
	src := t.TempDir()
	if err := copyTree(snapshotPath("alpine"), filepath.Join(src, "base"), false); err != nil {
		t.Fatal(err)
	}
	df := filepath.Join(src, "Dockerfile")
	if err := os.WriteFile(df, []byte("FROM scratch AS tools\nCOPY base /\nWORKDIR /work\nRUN --mount=type=cache,target=/cache set -e; test -z \"$HTTPS_PROXY\"; test ! -e /sys/class/net/eth0; grep -q 'NoNewPrivs:.*1' /proc/self/status; grep -q 'Seccomp:.*2' /proc/self/status; echo isolated >/cache/input\nRUN --mount=type=cache,target=/cache cat /cache/input >artifact\nUSER 65534:65534\nRUN test $(id -u) = 65534\nFROM scratch\nCOPY --from=tools /work/artifact /output\nUSER 65534:65534\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for i := 0; i < 2; i++ {
		out := t.TempDir()
		var logs bytes.Buffer
		m, err := BuildDockerfile(ctx, df, src, out, t.Logf, &logs)
		if err != nil {
			t.Fatalf("%v: %s", err, logs.String())
		}
		if m.User != "65534:65534" {
			t.Fatal("USER lost in image manifest")
		}
		if got, err := os.ReadFile(filepath.Join(out, "output")); err != nil || string(got) != "isolated\n" {
			t.Fatalf("bad output %q: %v", got, err)
		}
	}
}

func TestIntegrationBuildIsolationBridgeCleanup(t *testing.T) {
	itSetup(t)
	t.Setenv("STATION_BUILD_NETWORK", "bridge")
	t.Setenv("STATION_EGRESS", "0")
	root := t.TempDir()
	if err := copyTree(snapshotPath("alpine"), root, false); err != nil {
		t.Fatal(err)
	}
	if err := execRun(context.Background(), DFInstruction{Shell: "grep -q eth0 /proc/net/dev"}, root, "/", emptyBuildManifest(), io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := withNetState(func(s *networkState) error {
		for name := range s.Networks {
			if strings.HasPrefix(name, "station-build-") {
				t.Errorf("residual build bridge %s", name)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationBuildIsolationCancellation(t *testing.T) {
	itSetup(t)
	t.Setenv("STATION_BUILD_NETWORK", "none")
	root := t.TempDir()
	if err := copyTree(snapshotPath("alpine"), root, false); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	err := execRun(ctx, DFInstruction{Shell: "sleep 10"}, root, "/", emptyBuildManifest(), io.Discard)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

func TestBuildIsolationDockerignore(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	for name, data := range map[string]string{".dockerignore": "*.local\n!allowed.local\n", ".env": "private", "secret.local": "private", "allowed.local": "public"} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := copyPaths(src, []string{"."}, dst, "/", "/", true); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{".env", "secret.local"} {
		if _, err := os.Stat(filepath.Join(dst, file)); !os.IsNotExist(err) {
			t.Fatal("included", file)
		}
		if err := hashFilesForCache(io.Discard, src, []string{file}, true); err == nil {
			t.Fatal("hashed excluded file", file)
		}
	}
	if _, err := os.Stat(filepath.Join(dst, "allowed.local")); err != nil {
		t.Fatal(err)
	}
}
