package main

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestPublishAndIsolate(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "build")
	if err := os.Mkdir(src, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "app"), []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}
	if publishBuild(src, root, "..") == nil {
		t.Fatal("invalid name")
	}
	if err := publishBuild(src, root, "v1"); err != nil {
		t.Fatal(err)
	}
	if publishBuild(src, root, "v1") == nil {
		t.Fatal("duplicate accepted")
	}
	snap := filepath.Join(root, "v1")
	work := filepath.Join(root, "work")
	if err := copyTree(snap, work, false); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "app"), []byte("changed"), 0644); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(snap, "app")); err != nil || string(b) != "original" {
		t.Fatal("mutation leaked into snapshot")
	}
}
func BenchmarkPublish(b *testing.B) {
	root := b.TempDir()
	src := filepath.Join(root, "build")
	if err := os.Mkdir(src, 0755); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 1000; i++ {
		if err := os.WriteFile(filepath.Join(src, strconv.Itoa(i)), []byte("fixture"), 0644); err != nil {
			b.Fatal(err)
		}
	}
	dst := filepath.Join(root, "snapshot")
	b.Run("hardlinks", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if err := hardlinkCopy(src, dst); err != nil {
				b.Fatal(err)
			}
			b.StopTimer()
			if err := os.RemoveAll(dst); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
		}
	})
	b.Run("rename", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if err := publishBuild(src, root, "snapshot"); err != nil {
				b.Fatal(err)
			}
			b.StopTimer()
			if err := os.Rename(dst, src); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
		}
	})
}
