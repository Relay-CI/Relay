package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestScratchExecutable(t *testing.T) {
	src := t.TempDir()
	df := filepath.Join(src, "Dockerfile")
	if err := os.WriteFile(df, []byte("FROM scratch\nCOPY app /app\nENTRYPOINT [\"/app\"]\nCMD [\"serve\"]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "app"), []byte("fixture"), 0755); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	m, err := BuildDockerfile(context.Background(), df, src, out, func(string, ...any) {}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Entrypoint) != 1 || m.Entrypoint[0] != "/app" || len(m.Cmd) != 1 || m.Cmd[0] != "serve" {
		t.Fatalf("%+v", m)
	}
	if fi, err := os.Stat(filepath.Join(out, "app")); err != nil || fi.Mode()&0111 == 0 {
		t.Fatal("missing executable")
	}
}
