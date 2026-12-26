package main

// Snapshots use hard links for immutable build outputs only. Writable
// containers need an overlay or an independent copy.
//
// Commands:
//   station snapshot save  <name> <rootfs-dir>  — commit rootfs as an image
//   station snapshot load  <name> <dest-dir>    — materialize a working copy
//   station snapshot list                       — list saved images
//   station snapshot delete <name>              — remove an image
//
// Integration with run:
//   station run --image <name> <cmd> [args...]  — run from a fresh snapshot
//   copy. The working copy is removed when the container is stopped.

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ─── paths ────────────────────────────────────────────────────────────────────

func snapshotStore() string {
	return filepath.Join(stateBaseDir(), "snapshots")
}

func snapshotPath(name string) string {
	return filepath.Join(snapshotStore(), name)
}

func workdirPath(containerID string) string {
	return filepath.Join(stateBaseDir(), "workdirs", containerID)
}

// ─── hardlink copy ────────────────────────────────────────────────────────────

// hardlinkCopy recursively copies src to dst, using hard links for regular
// files so unchanged data costs zero extra disk space. Copies keep the owner and
// permissions of the source: an app that is not root depends on both.
func hardlinkCopy(src, dst string) error {
	srcAbs, err := filepath.Abs(src)
	if err != nil {
		return err
	}
	return copyTree(srcAbs, dst, true)
}

func copyTree(srcAbs, dst string, linkFiles bool) error {
	return filepath.Walk(srcAbs, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcAbs, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)

		// Symlink — recreate with the same target.
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			_ = os.Remove(target) // remove stale entry
			if err := os.Symlink(link, target); err != nil {
				return err
			}
			return copyOwnerAndMode(target, info)
		}

		if info.IsDir() {
			if err := os.MkdirAll(target, info.Mode()); err != nil {
				return err
			}
			return copyOwnerAndMode(target, info)
		}

		// Skip special files (devices, sockets, named pipes, etc.) — they
		// cannot be meaningfully copied and opening them may return errors
		// (e.g. /dev/autofs returns "invalid argument" on read).
		if !info.Mode().IsRegular() {
			return nil
		}

		if !linkFiles {
			if err := copyFile(path, target, info.Mode()); err != nil {
				return err
			}
			return copyOwnerAndMode(target, info)
		}
		_ = os.Remove(target) // unlink stale copy first
		if err := os.Link(path, target); err != nil {
			// Hard links across filesystems fail; fall back to data copy.
			if cpErr := copyFile(path, target, info.Mode()); cpErr != nil {
				return cpErr
			}
			return copyOwnerAndMode(target, info)
		}
		return nil
	})
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	return err
}

// ─── commands ─────────────────────────────────────────────────────────────────

func cmdSnapshotSave(name, srcDir string) {
	if err := saveSnapshot(name, srcDir); err != nil {
		die("save snapshot: %v", err)
	}
	fmt.Printf("saved %s\n", snapshotPath(name))
}

func validSnapshotName(name string) bool {
	if !filepath.IsLocal(name) || name == "." || strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") || len(name) > 255 {
		return false
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}
func snapshotDirectory(name string) (string, error) {
	if !validSnapshotName(name) {
		return "", fmt.Errorf("invalid snapshot name")
	}
	dir := snapshotPath(name)
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("snapshot must be a directory")
	}
	return dir, nil
}

// A caller-controlled source must not share writable inodes with a snapshot.
// Copy privately before publishing. Build outputs use the direct rename path.
func saveSnapshot(name, src string) error {
	if !validSnapshotName(name) {
		return fmt.Errorf("invalid snapshot name")
	}
	if info, err := os.Lstat(src); err != nil || !info.IsDir() {
		return fmt.Errorf("snapshot source must be a directory")
	}
	return stageSnapshotCopy(src, snapshotStore(), name)
}
func stageSnapshotCopy(src, store, name string) error {
	if err := os.MkdirAll(store, 0755); err != nil {
		return err
	}
	temp, err := os.MkdirTemp(store, ".stage-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	src, err = filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	src, err = filepath.Abs(src)
	if err != nil {
		return err
	}
	realTemp, err := filepath.EvalSymlinks(temp)
	if err != nil {
		return err
	}
	realTemp, err = filepath.Abs(realTemp)
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(src, realTemp); err == nil && filepath.IsLocal(rel) {
		return fmt.Errorf("destination inside source")
	}
	tree := filepath.Join(temp, "root")
	if err := copyTree(src, tree, false); err != nil {
		return err
	}
	return publishBuild(tree, store, name)
}
func cmdSnapshotLoad(name, destDir string) {
	src, err := snapshotDirectory(name)
	if err != nil {
		die("snapshot: %v", err)
	}
	dest := mustAbs(destDir)
	if err := stageSnapshotCopy(src, filepath.Dir(dest), filepath.Base(dest)); err != nil {
		die("load: %v", err)
	}
	fmt.Printf("loaded %s\n", dest)
}

func cmdSnapshotList() {
	entries, err := os.ReadDir(snapshotStore())
	if err != nil {
		fmt.Println("no snapshots")
		return
	}
	if len(entries) == 0 {
		fmt.Println("no snapshots")
		return
	}
	fmt.Printf("%-20s  %s\n", "NAME", "PATH")
	for _, e := range entries {
		if e.IsDir() && validSnapshotName(e.Name()) {
			fmt.Printf("%-20s  %s\n", e.Name(), snapshotPath(e.Name()))
		}
	}
}

func cmdSnapshotDelete(name string) {
	dest, err := snapshotDirectory(name)
	if err != nil {
		die("snapshot %q not found", name)
	}
	if err := os.RemoveAll(dest); err != nil {
		die("delete: %v", err)
	}
	fmt.Printf("snapshot %q deleted\n", name)
}

// prepareImageWorkdir creates an independent writable copy of a named snapshot for
// use as a container rootfs. The container record stores the workdir path so
// cmdStop can clean it up.
func prepareImageWorkdir(image, containerID string) (string, error) {
	src, _, err := resolveImageRootfs(image)
	if err != nil {
		return "", err
	}
	dest := workdirPath(containerID)
	if err := os.MkdirAll(dest, 0755); err != nil {
		return "", fmt.Errorf("create workdir: %w", err)
	}
	if err := copyTree(src, dest, false); err != nil {
		_ = os.RemoveAll(dest)
		return "", fmt.Errorf("workdir copy: %w", err)
	}
	return dest, nil
}

func publishBuild(src, store, name string) error {
	if !validSnapshotName(name) {
		return fmt.Errorf("invalid snapshot name %q", name)
	}
	if err := os.MkdirAll(store, 0755); err != nil {
		return err
	}
	dest := filepath.Join(store, name)
	if _, err := os.Lstat(dest); err == nil {
		return fmt.Errorf("snapshot %q already exists", name)
	} else if !os.IsNotExist(err) {
		return err
	}
	return publishNoReplace(src, dest)
}
