package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// A stage is an overlay of its base image and one layer per RUN. A layer holds
// everything since the RUN before it, including copied files. An unchanged
// prefix of a Dockerfile is mounted again instead of run again.

// Mount options must fit in one page. Stages beyond that keep building, with
// the remaining steps in one uncached layer.
const maxOverlayOptions = 3900

type buildOverlay struct {
	base, merged, upper, work string
	lowers                    []string // base image first
	id                        string   // identifies the files in lowers
	mounted, uncached         bool
}

func newBuildOverlay(lowers []string, id string) (*buildOverlay, error) {
	o := &buildOverlay{base: filepath.Join(stateBaseDir(), "build-overlays", randID()), lowers: append([]string(nil), lowers...), id: id}
	o.merged = filepath.Join(o.base, "merged")
	if err := os.MkdirAll(o.merged, 0755); err != nil {
		return nil, err
	}
	if err := o.mount(); err != nil {
		o.Close()
		return nil, err
	}
	return o, nil
}

func (o *buildOverlay) options(lowers []string) string {
	reversed := make([]string, len(lowers))
	for i, dir := range lowers {
		reversed[len(lowers)-1-i] = dir
	}
	return "lowerdir=" + strings.Join(reversed, ":")
}

// mount puts an empty writable layer on top of lowers.
func (o *buildOverlay) mount() error {
	dir, err := os.MkdirTemp(o.base, "layer-")
	if err != nil {
		return err
	}
	o.upper, o.work = filepath.Join(dir, "fs"), filepath.Join(dir, "work")
	for _, d := range []string{o.upper, o.work} {
		if err := os.Mkdir(d, 0755); err != nil {
			return err
		}
	}
	// The root of the mount takes its mode and owner from the top layer.
	if info, err := os.Stat(o.lowers[len(o.lowers)-1]); err == nil {
		if err := os.Chmod(o.upper, info.Mode()); err != nil {
			return err
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			if err := os.Chown(o.upper, int(st.Uid), int(st.Gid)); err != nil {
				return err
			}
		}
	}
	opts := o.options(o.lowers) + ",upperdir=" + o.upper + ",workdir=" + o.work
	if err := syscall.Mount("overlay", o.merged, "overlay", syscall.MS_NODEV|syscall.MS_NOSUID, opts); err != nil {
		return fmt.Errorf("overlay mount: %w", err)
	}
	o.mounted = true
	return nil
}

func (o *buildOverlay) unmount() error {
	if !o.mounted {
		return nil
	}
	if err := syscall.Unmount(o.merged, 0); err != nil {
		return fmt.Errorf("overlay unmount: %w", err)
	}
	o.mounted = false
	return nil
}

func (o *buildOverlay) Close() {
	if o.mounted {
		if err := syscall.Unmount(o.merged, syscall.MNT_DETACH); err != nil {
			return // never delete through a mount
		}
		o.mounted = false
	}
	_ = os.RemoveAll(o.base)
}

func (o *buildOverlay) fits(layer string) bool {
	return len(o.options(append(append([]string(nil), o.lowers...), layer)))+2*len(o.upper)+64 < maxOverlayOptions
}

// restore mounts the longest unchanged run of layers and returns how many
// instructions they cover.
func (o *buildOverlay) restore(stage DFStage, keys []string) (int, error) {
	covered, lowers, id := 0, o.lowers, o.id
	for step, ins := range stage.Instructions {
		if ins.Kind != DFRun {
			continue
		}
		dir := buildLayerDir(keys[step], id)
		meta := loadBuildLayer(dir)
		if meta == nil || !o.fits(filepath.Join(dir, "fs")) {
			break
		}
		now := time.Now()
		_ = os.Chtimes(filepath.Join(dir, "layer.json"), now, now)
		lowers, id = append(append([]string(nil), lowers...), filepath.Join(dir, "fs")), meta.ID
		o.lowers, o.id, covered = lowers, id, step+1
	}
	if covered == 0 {
		return 0, nil
	}
	if err := o.unmount(); err != nil {
		return 0, err
	}
	return covered, o.mount()
}

// commit turns the writable layer into a cached one and starts a new one.
func (o *buildOverlay) commit(key string) error {
	dir := buildLayerDir(key, o.id)
	if key == "" || o.uncached || !o.fits(filepath.Join(dir, "fs")) {
		o.uncached = true
		return nil
	}
	if err := o.unmount(); err != nil {
		return err
	}
	_ = os.RemoveAll(o.work)
	meta, err := publishBuildLayer(filepath.Dir(o.upper), dir)
	if err != nil {
		// Another build published the same step, or the cache is not writable.
		// This build goes on with its own files.
		o.uncached = true
		o.lowers, o.id = append(o.lowers, o.upper), randID()
		return o.mount()
	}
	o.lowers, o.id = append(o.lowers, filepath.Join(dir, "fs")), meta.ID
	return o.mount()
}

func publishBuildLayer(staged, dir string) (buildLayer, error) {
	meta := buildLayer{ID: randID(), Boot: bootID(), Bytes: treeBytes(filepath.Join(staged, "fs"))}
	data, err := json.Marshal(meta)
	if err == nil {
		err = os.WriteFile(filepath.Join(staged, "layer.json"), data, 0600)
	}
	if err == nil {
		err = os.Rename(staged, dir)
	}
	return meta, err
}

// freeze makes the finished stage read only, so later stages can share it.
func (o *buildOverlay) freeze(key string) error {
	if err := o.unmount(); err != nil {
		return err
	}
	o.lowers = append(o.lowers, o.upper)
	if key == "" || o.uncached {
		o.id = randID()
	} else {
		// Only COPY and WORKDIR came after the last layer: same input, same files.
		o.id = hashStrings("tail", key, o.id)
	}
	if err := syscall.Mount("overlay", o.merged, "overlay", syscall.MS_NODEV|syscall.MS_NOSUID|syscall.MS_RDONLY, o.options(o.lowers)); err != nil {
		return fmt.Errorf("overlay mount: %w", err)
	}
	o.mounted = true
	return nil
}

type buildLayer struct {
	ID     string `json:"id"`
	Boot   string `json:"boot"`
	Bytes  int64  `json:"bytes"`
	Stored bool   `json:"stored,omitempty"` // had time to reach the disk
}

func buildLayersDir() string { return filepath.Join(stateBaseDir(), "build-layers") }

// buildLayerDir names a layer after its instructions and the exact files below
// it. A layer built on other files is never found.
func buildLayerDir(key, below string) string {
	return filepath.Join(buildLayersDir(), hashStrings(key, below)[:32])
}

func loadBuildLayer(dir string) *buildLayer {
	data, err := os.ReadFile(filepath.Join(dir, "layer.json"))
	if err != nil {
		return nil
	}
	var meta buildLayer
	if json.Unmarshal(data, &meta) != nil || meta.ID == "" {
		return nil
	}
	// Layers are not synced when written. After a power loss, a recent one may
	// have empty files.
	if !meta.Stored && meta.Boot != bootID() {
		return nil
	}
	return &meta
}

func bootID() string {
	data, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(data))
}

func hashStrings(values ...string) string {
	h := sha256.New()
	for _, v := range values {
		fmt.Fprintf(h, "%q:", v)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// baseLayerID changes when an image is pulled again under the same name.
func baseLayerID(image, rootfs string) string {
	info, err := os.Stat(filepath.Join(rootfs, "station-manifest.json"))
	if err != nil {
		return randID()
	}
	inode := uint64(0)
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		inode = st.Ino
	}
	return hashStrings("image", image, rootfs, fmt.Sprint(inode, info.ModTime().UnixNano()))
}

// instructionKeys returns one cache key per instruction, covering it and all
// before it. Copied files count by content. Keys are empty from the first
// instruction whose input cannot be determined.
func instructionKeys(stage DFStage, contextDir string, stageDirs map[string]string, final bool) []string {
	keys := make([]string, len(stage.Instructions))
	// Only intermediate stages need a tail identity for later FROM steps.
	// Skip reading final assets and binaries just to hash them a second time.
	steps := stage.Instructions
	if final {
		for len(steps) > 0 && steps[len(steps)-1].Kind != DFRun {
			steps = steps[:len(steps)-1]
		}
	}
	scope, err := filepath.Abs(contextDir)
	if err != nil {
		return keys
	}
	// Layers are not shared between applications.
	key := hashStrings("layers-v1", scope, os.Getenv("STATION_BUILD_NETWORK"))
	for i, ins := range steps {
		h := sha256.New()
		fmt.Fprintf(h, "%s:", key)
		if err := json.NewEncoder(h).Encode(ins); err != nil {
			return keys
		}
		if ins.Kind == DFCopy {
			src, err := resolveCopySrc(ins, "", stageDirs, contextDir)
			if err != nil || hashFilesForCache(h, src, ins.Srcs, ins.FromStage == "") != nil {
				return keys
			}
		}
		key = hex.EncodeToString(h.Sum(nil))
		keys[i] = key
	}
	return keys
}

func treeBytes(dir string) (total int64) {
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil {
			if info, err := d.Info(); err == nil {
				if st, ok := info.Sys().(*syscall.Stat_t); ok {
					total += st.Blocks * 512
				}
			}
		}
		return nil
	})
	return total
}

// holdBuildLayers keeps layers in place for one build. The last build to
// finish prunes them.
func holdBuildLayers() (func(), error) {
	_ = os.MkdirAll(buildLayersDir(), 0700)
	lock, err := os.OpenFile(filepath.Join(buildLayersDir(), ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		// Not writable, so nothing is cached or pruned here either. Images made
		// only of COPY build without root.
		return func() {}, nil
	}
	for {
		if err = unix.Flock(int(lock.Fd()), unix.LOCK_SH); !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		lock.Close()
		return nil, err
	}
	return func() {
		defer lock.Close()
		if unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) == nil {
			pruneBuildLayers(buildLayerBudget())
		}
	}, nil
}

// buildLayerBudget is STATION_BUILD_CACHE_MB, or a tenth of the disk up to 10 GB.
func buildLayerBudget() int64 {
	if mb, err := strconv.ParseInt(strings.TrimSpace(os.Getenv("STATION_BUILD_CACHE_MB")), 10, 64); err == nil && mb >= 0 {
		return mb << 20
	}
	budget := int64(10 << 30)
	var disk unix.Statfs_t
	if unix.Statfs(buildLayersDir(), &disk) == nil {
		budget = min(budget, int64(disk.Blocks)*int64(disk.Bsize)/10)
	}
	return budget
}

// pruneBuildLayers needs the exclusive lock. It removes the least recently used
// layers over the budget, and leftovers.
func pruneBuildLayers(budget int64) {
	entries, _ := os.ReadDir(buildLayersDir())
	type layer struct {
		dir  string
		used time.Time
		size int64
	}
	var layers []layer
	total := int64(0)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(buildLayersDir(), entry.Name())
		file := filepath.Join(dir, "layer.json")
		meta := loadBuildLayer(dir)
		info, err := os.Stat(file)
		if meta == nil || err != nil {
			_ = os.RemoveAll(dir)
			continue
		}
		if created, err := os.Stat(filepath.Join(dir, "fs")); !meta.Stored && err == nil && time.Since(changeTime(created)) > 5*time.Minute {
			// The kernel writes files back within about half a minute.
			meta.Stored = true
			if data, err := json.Marshal(meta); err == nil && atomicWriteFile(file, data, 0600) == nil {
				_ = os.Chtimes(file, info.ModTime(), info.ModTime())
			}
		}
		layers = append(layers, layer{dir, info.ModTime(), meta.Bytes})
		total += meta.Bytes
	}
	sort.Slice(layers, func(i, j int) bool { return layers[i].used.Before(layers[j].used) })
	for _, l := range layers {
		if total <= budget {
			break
		}
		if os.RemoveAll(l.dir) == nil {
			total -= l.size
		}
	}
	// Earlier releases copied whole stages here and never removed them. A build
	// of such a release may still be running during an upgrade.
	old := filepath.Join(stateBaseDir(), "stage-cache")
	groups, _ := filepath.Glob(filepath.Join(old, "*", "*"))
	for _, dir := range groups {
		if info, err := os.Lstat(dir); err == nil && time.Since(changeTime(info)) > time.Hour {
			_ = os.RemoveAll(dir)
			_ = os.Remove(filepath.Dir(dir))
		}
	}
	_ = os.Remove(old)
}

func changeTime(info os.FileInfo) time.Time {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return time.Unix(int64(st.Ctim.Sec), int64(st.Ctim.Nsec))
	}
	return info.ModTime()
}
