//go:build linux

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Images that run as another user need their own files and a writable /tmp.
func TestCopyTreeKeepsOwnerAndMode(t *testing.T) {
	src := t.TempDir()
	want := map[string]os.FileMode{"tmp": 0777 | os.ModeSticky, "data": 0770, "data/file": 0666, "run.sh": 0755}
	for _, dir := range []string{"tmp", "data"} {
		if err := os.Mkdir(filepath.Join(src, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{"data/file", "run.sh"} {
		if err := os.WriteFile(filepath.Join(src, file), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	root := os.Geteuid() == 0
	for name, mode := range want {
		if root {
			if err := os.Chown(filepath.Join(src, name), 101, 102); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(filepath.Join(src, name), mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("data", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}
	for _, link := range []bool{false, true} {
		dst := filepath.Join(t.TempDir(), "copy")
		if err := copyTree(src, dst, link); err != nil {
			t.Fatal(err)
		}
		for name, mode := range want {
			st, err := os.Lstat(filepath.Join(dst, name))
			if err != nil {
				t.Fatal(err)
			}
			if got := st.Mode() & (os.ModePerm | os.ModeSticky); got != mode {
				t.Errorf("link=%v %s: mode %v, want %v", link, name, got, mode)
			}
			if owner := st.Sys().(*syscall.Stat_t); root && (owner.Uid != 101 || owner.Gid != 102) {
				t.Errorf("link=%v %s: owner %d:%d, want 101:102", link, name, owner.Uid, owner.Gid)
			}
		}
	}
}
