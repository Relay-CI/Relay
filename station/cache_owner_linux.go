//go:build linux

package main

import (
	"os"
	"syscall"
)

// copyOwnerAndMode gives a new copy the owner and the full mode of its source.
// The umask has trimmed the mode by now, and changing the owner clears
// set-user-ID bits, so the mode comes last. Only root can change owners.
func copyOwnerAndMode(target string, from os.FileInfo) error {
	if st, ok := from.Sys().(*syscall.Stat_t); ok && os.Geteuid() == 0 {
		if err := os.Lchown(target, int(st.Uid), int(st.Gid)); err != nil {
			return err
		}
	}
	if from.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	return os.Chmod(target, from.Mode())
}
