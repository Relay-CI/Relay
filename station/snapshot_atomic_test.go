package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSnapshotAtomicImport(t *testing.T) {
	state := t.TempDir()
	t.Setenv("STATION_STATE_DIR", state)
	src := t.TempDir()
	input := filepath.Join(src, "file")
	if err := os.WriteFile(input, []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", ".", "..", "../parent", "a/child", "a\\child", "/root", "bad:tag", ".stage-123", "name."} {
		if saveSnapshot(name, src) == nil {
			t.Fatalf("unsafe name %q", name)
		}
	}
	if err := saveSnapshot("v1", src); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(input, []byte("second"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := saveSnapshot("v1", src); err == nil {
		t.Fatal("overwrote immutable snapshot")
	}
	if b, err := os.ReadFile(filepath.Join(snapshotPath("v1"), "file")); err != nil || string(b) != "first" {
		t.Fatal(err, string(b))
	}
	if err := saveSnapshot("recursive", state); err == nil {
		t.Fatal("recursive output accepted")
	}
	if _, err := os.Stat(snapshotPath("recursive")); !os.IsNotExist(err) {
		t.Fatal("published failed copy")
	}
}
