//go:build linux

package main

// Dockerfile builder — Linux implementation.
//
// Executes each stage of a multi-stage Dockerfile using Station's own
// namespace isolation:
//   - Each stage gets a fresh rootfs directory.
//   - FROM pulls the base image via oci.go.
//   - WORKDIR/ENV/COPY execute on the host (no namespace needed).
//   - RUN executes via Station with namespace, cgroup and syscall isolation so install commands
//     (npm ci, pip install, go build) run isolated from the host.
//   - The final stage's rootfs becomes the container image.
//
// No Docker daemon required. Build speed is significantly faster because
// there are no image layers to hash, push, or pull after the first build.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
	"golang.org/x/sys/unix"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// BuildDockerfile executes the Dockerfile at dockerfilePath with build context
// contextDir. Writes the final rootfs to outDir and returns a BuildManifest
// (CMD, ENV, EXPOSE). outDir is created if it does not exist.
// ctx is used to cancel in-progress RUN commands when the caller disconnects.
func BuildDockerfile(ctx context.Context, dockerfilePath, contextDir, outDir string, logf func(string, ...any), logw io.Writer) (*BuildManifest, error) {
	df, err := ParseDockerfile(dockerfilePath)
	if err != nil {
		return nil, fmt.Errorf("parse Dockerfile: %w", err)
	}
	if len(df.Stages) == 0 {
		return nil, fmt.Errorf("Dockerfile has no stages")
	}

	cache, err := os.MkdirTemp("", "station-run-cache-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(cache)
	ctx = context.WithValue(ctx, buildCacheContextKey{}, cache)
	stageDirs := make(map[string]string)
	var finalManifest *BuildManifest

	sctx := stageCtx{
		ctx:         ctx,
		outDir:      outDir,
		stageDirs:   stageDirs,
		stageHashes: make(map[string]string),
		contextDir:  contextDir,
		logf:        logf,
		logw:        logw,
	}

	for i, stage := range df.Stages {
		isFinal := i == len(df.Stages)-1
		m, stageDir, owned, err := buildStage(i, stage, isFinal, sctx)
		if err != nil {
			return nil, fmt.Errorf("stage %d (%s): %w", i, stage.Image, err)
		}
		stageDirs[fmt.Sprintf("%d", i)] = stageDir
		if stage.Name != "" {
			stageDirs[strings.ToLower(stage.Name)] = stageDir
		}
		finalManifest = m
		if !isFinal && owned {
			defer os.RemoveAll(stageDir) //nolint:gocritic
		}
	}

	if finalManifest == nil {
		finalManifest = &BuildManifest{Env: map[string]string{}}
	}
	if err := saveManifest(outDir, finalManifest); err != nil {
		return nil, fmt.Errorf("save manifest: %w", err)
	}
	return finalManifest, nil
}

// stageCtx carries the shared context passed to every stage execution.
type stageCtx struct {
	ctx         context.Context
	outDir      string
	stageDirs   map[string]string
	stageHashes map[string]string // stage name → cache key computed after build
	contextDir  string
	logf        func(string, ...any)
	logw        io.Writer
}

type stageWorkspace struct {
	rootfs   string // merged overlayfs dir, or plain dir when overlay unavailable
	upperDir string // overlayfs upper layer; empty when not overlay-backed
	baseDir  string // base rootfs used as the overlay lower dir; empty when not overlay-backed
	cleanup  func()
}

func (w *stageWorkspace) Close() {
	if w == nil || w.cleanup == nil {
		return
	}
	w.cleanup()
	w.cleanup = nil
}

// buildStage executes one Dockerfile stage and returns its manifest, rootfs
// dir, and whether the caller owns that directory and should remove it later.
func buildStage(idx int, stage DFStage, isFinal bool, ctx stageCtx) (*BuildManifest, string, bool, error) {
	as := ""
	if stage.Name != "" {
		as = " AS " + stage.Name
	}
	ctx.logf("[build] stage %d: FROM %s%s", idx, stage.Image, as)

	keepStage := false
	stageDir := ctx.outDir
	if !isFinal {
		var err error
		base, ok := ctx.ctx.Value(buildCacheContextKey{}).(string)
		if !ok {
			return nil, "", false, fmt.Errorf("missing private build workspace")
		}
		stageDir, err = os.MkdirTemp(base, "station-stage-*")
		if err != nil {
			return nil, "", false, err
		}
		defer func() {
			if !keepStage {
				os.RemoveAll(stageDir)
			}
		}()
	}
	if entries, err := os.ReadDir(stageDir); err == nil && len(entries) > 0 {
		return nil, "", false, fmt.Errorf("refusing nonempty stage output")
	}
	if err := os.MkdirAll(stageDir, 0755); err != nil {
		return nil, "", false, fmt.Errorf("mkdir: %w", err)
	}
	if !isFinal {
		if err := os.Chmod(stageDir, 0755); err != nil {
			return nil, "", false, err
		}
	}

	// ── stage cache: check for a prior build with identical inputs ─────────────
	var cacheKey string
	if !isFinal {
		if key, ok := stageInputHash(stage, ctx.contextDir, ctx.stageDirs, ctx.stageHashes); ok {
			cacheKey = key
			cacheDir := stageCacheDir(key)
			if fi, err := os.Stat(cacheDir); err == nil && fi.IsDir() {
				ctx.logf("[build] stage %d: cache hit", idx)
				if m, err := loadManifest(cacheDir); err == nil {
					if m == nil {
						m = &BuildManifest{Env: map[string]string{}}
					}
					recordStageHash(idx, stage, cacheKey, ctx.stageHashes)
					return m, cacheDir, false, nil
				}
				ctx.logf("[build] stage %d: cache restore failed, rebuilding", idx)

			}
		}
	}

	baseManifest, workspace, err := prepareStageRootfs(idx, stage, stageDir, ctx.stageDirs, ctx.logf)
	if err != nil {
		return nil, stageDir, true, err
	}
	defer workspace.Close()
	rootfs := workspace.rootfs

	m := manifestFromBase(baseManifest)
	workdir := firstNonEmptyStr(m.WorkDir, "/")

	// An explicit entrypoint clears the base image's default arguments.
	for _, ins := range stage.Instructions {
		if ins.Kind == DFEntrypoint {
			m.Cmd = nil
			break
		}
	}
	for step, ins := range stage.Instructions {
		// RUN, ENV and ARG values may contain build secrets.
		ctx.logf("[build] stage %d step %d/%d: %s", idx, step+1, len(stage.Instructions), ins.Kind)
		var execErr error
		workdir, execErr = execInstruction(ctx.ctx, ins, rootfs, workdir, m, ctx.stageDirs, ctx.contextDir, ctx.logw)
		if execErr != nil {
			return nil, stageDir, true, execErr
		}
	}
	if err := saveManifest(rootfs, m); err != nil {
		return nil, stageDir, true, fmt.Errorf("save stage manifest: %w", err)
	}

	// ── stage cache: persist this build for future runs ───────────────────────
	if !isFinal && cacheKey != "" {
		cacheDir := stageCacheDir(cacheKey)
		if mkErr := os.MkdirAll(filepath.Dir(cacheDir), 0755); mkErr == nil {
			if saveErr := saveStageCache(workspace, cacheDir, m); saveErr == nil {
				recordStageHash(idx, stage, cacheKey, ctx.stageHashes)
				return m, cacheDir, false, nil
			}
		}
		recordStageHash(idx, stage, cacheKey, ctx.stageHashes)
	}

	if err := materializeStageRootfs(rootfs, stageDir); err != nil {
		return nil, stageDir, true, fmt.Errorf("materialize stage rootfs: %w", err)
	}

	keepStage = true
	return m, stageDir, true, nil
}

// prepareStageRootfs resolves the FROM base and exposes it as a writable stage
// workspace. Overlayfs avoids copying the whole base rootfs before RUN.
func prepareStageRootfs(idx int, stage DFStage, stageDir string, stageDirs map[string]string, logf func(string, ...any)) (*BuildManifest, *stageWorkspace, error) {
	if strings.EqualFold(stage.Image, "scratch") {
		return emptyBuildManifest(), &stageWorkspace{rootfs: stageDir}, nil
	}
	baseRootfs, baseManifest, err := resolveStageBase(idx, stage, stageDirs, logf)
	if err != nil {
		return nil, nil, err
	}
	if overlayRootfs, upperDir, cleanup, overlayErr := createBuildOverlayRootfs(baseRootfs); overlayErr == nil {
		return baseManifest, &stageWorkspace{rootfs: overlayRootfs, upperDir: upperDir, baseDir: baseRootfs, cleanup: cleanup}, nil
	}
	if err := copyTree(baseRootfs, stageDir, false); err != nil {
		return nil, nil, fmt.Errorf("seed rootfs from %s: %w", stage.Image, err)
	}
	return baseManifest, &stageWorkspace{rootfs: stageDir}, nil
}

// resolveStageBase returns the rootfs directory and manifest for a stage's
// FROM instruction without copying the files yet.
func resolveStageBase(idx int, stage DFStage, stageDirs map[string]string, logf func(string, ...any)) (string, *BuildManifest, error) {
	if prev, ok := stageDirs[strings.ToLower(stage.Image)]; ok {
		logf("[build] stage %d: base = stage %s", idx, stage.Image)
		m, _ := loadManifest(prev)
		return prev, m, nil
	}
	rootfs, m, err := PullImage(stage.Image, logf)
	if err != nil {
		return "", nil, fmt.Errorf("pull %s: %w", stage.Image, err)
	}
	return rootfs, m, nil
}

func createBuildOverlayRootfs(lowerDir string) (merged, upper string, cleanup func(), err error) {
	base := filepath.Join(stateBaseDir(), "build-overlays", randID())
	merged = filepath.Join(base, "merged")
	upper = filepath.Join(base, "upper")
	work := filepath.Join(base, "work")
	for _, dir := range []string{merged, upper, work} {
		if mkErr := os.MkdirAll(dir, 0755); mkErr != nil {
			_ = os.RemoveAll(base)
			return "", "", nil, fmt.Errorf("overlay dir setup: %w", mkErr)
		}
	}
	opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", lowerDir, upper, work)
	if mountErr := syscall.Mount("overlay", merged, "overlay", syscall.MS_NODEV|syscall.MS_NOSUID, opts); mountErr != nil {
		_ = os.RemoveAll(base)
		return "", "", nil, fmt.Errorf("overlay mount: %w", mountErr)
	}
	cleanup = func() {
		_ = syscall.Unmount(merged, 0)
		_ = os.RemoveAll(base)
	}
	return merged, upper, cleanup, nil
}

// Snapshot the merged mount. Copying upper and lower trees separately loses
// whiteouts and can follow lower-layer symlinks when installing upper files.
func saveStageCache(workspace *stageWorkspace, cacheDir string, m *BuildManifest) error {
	tmp, err := os.MkdirTemp(filepath.Dir(cacheDir), ".stage-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err = hardlinkCopy(workspace.rootfs, tmp); err != nil {
		return err
	}
	if err = saveManifest(tmp, m); err != nil {
		return err
	}
	if err = os.Chmod(tmp, 0755); err != nil {
		return err
	}
	return os.Rename(tmp, cacheDir)
}

func materializeStageRootfs(src, dest string) error {
	if src == dest {
		return nil
	}
	_ = os.RemoveAll(dest)
	return hardlinkCopy(src, dest)
}

// manifestFromBase clones a base manifest into a new mutable one.
func manifestFromBase(base *BuildManifest) *BuildManifest {
	m := &BuildManifest{Env: map[string]string{}}
	if base == nil {
		return m
	}
	m.User = base.User
	m.Cmd = base.Cmd
	m.Entrypoint = base.Entrypoint
	m.Port = base.Port
	m.WorkDir = base.WorkDir
	for k, v := range base.Env {
		m.Env[k] = v
	}
	return m
}

// execInstruction runs one Dockerfile instruction, mutating m and returning
// the (possibly updated) workdir.
func execInstruction(ctx context.Context, ins DFInstruction, stageDir, workdir string, m *BuildManifest, stageDirs map[string]string, contextDir string, logw io.Writer) (string, error) {
	switch ins.Kind {
	case DFWorkdir:
		workdir = resolveContainerPath(workdir, ins.Path)
		m.WorkDir = workdir
		root, err := os.OpenRoot(stageDir)
		if err != nil {
			return workdir, err
		}
		defer root.Close()
		if err = root.MkdirAll(filepath.Clean(strings.TrimPrefix(workdir, "/")), 0755); err != nil {
			return workdir, err
		}
	case DFUser:
		m.User = ins.Path
	case DFEnv:
		m.Env[ins.EnvKey] = ins.EnvVal
	case DFExpose:
		if ins.Port > 0 {
			m.Port = ins.Port
		}
	case DFCmd:
		m.Cmd = ins.Cmd
	case DFEntrypoint:
		m.Entrypoint = ins.Cmd
	case DFCopy:
		src, err := resolveCopySrc(ins, stageDir, stageDirs, contextDir)
		if err != nil {
			return workdir, fmt.Errorf("COPY --from: %w", err)
		}
		destPath := resolveContainerPath(workdir, ins.Dest)
		if err := copyPaths(src, ins.Srcs, stageDir, destPath, ins.Dest, ins.FromStage == ""); err != nil {
			return workdir, fmt.Errorf("COPY %v → %s: %w", ins.Srcs, ins.Dest, err)
		}
	case DFRun:
		if err := execRun(ctx, ins, stageDir, workdir, m, logw); err != nil {
			return workdir, err
		}
	}
	return workdir, nil
}

// RUN never consumes the daemon environment, /dev tree or a shared writable
// dependency cache. Cache mounts are private to this build, including stages.
type buildCacheContextKey struct{}

func execRun(ctx context.Context, ins DFInstruction, stageDir, workdir string, m *BuildManifest, logw io.Writer) (result error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if os.Getuid() != 0 {
		return fmt.Errorf("isolated RUN requires cgroup delegation and root")
	}
	id := randHex(8)
	rec := &ContainerRecord{
		ID: id, Dir: stageDir, ContainerCwd: workdir,
		Command: []string{"/bin/sh", "-c", ins.Shell},
		UserEnv: m.Env, User: m.User, NetMode: "none",
		Limits: ResourceLimits{PidsLimit: 512, CPUs: 2, MemoryBytes: 2 << 30},
	}
	for _, mount := range ins.RunMounts {
		if mount.Type != "cache" || strings.TrimSpace(mount.Target) == "" || strings.ContainsAny(mount.Target, ",:") {
			return fmt.Errorf("unsupported RUN mount %q at %q", mount.Type, mount.Target)
		}
		base, _ := ctx.Value(buildCacheContextKey{}).(string)
		if base == "" {
			return fmt.Errorf("missing private build cache")
		}
		key := sha256.Sum256([]byte(firstNonEmptyStr(mount.ID, mount.Source, mount.Target)))
		src := filepath.Join(base, fmt.Sprintf("%x", key))
		if err := os.MkdirAll(src, 0700); err != nil {
			return err
		}
		target := resolveContainerPath(workdir, mount.Target)
		if target == "/" {
			return fmt.Errorf("cache mount cannot cover root")
		}
		rec.Volumes = append(rec.Volumes, src+":"+target)
	}
	switch os.Getenv("STATION_BUILD_NETWORK") {
	case "", "none":
	case "bridge":
		rec.NetMode = "bridge"
		rec.Network = "station-build-" + id
		if err := prepareNetworkEnv(rec); err != nil {
			return err
		}
		defer func() {
			forgetContainerNetwork(rec)
			if cleanupErr := removeUnusedNetworkByName(rec.Network); cleanupErr != nil && result == nil {
				result = fmt.Errorf("release build bridge: %w", cleanupErr)
			}
		}()
		cleanup, err := allowBuildForwarding(rec, logw)
		if err != nil {
			return fmt.Errorf("configure build forwarding: %w", err)
		}
		if cleanup != nil {
			defer func() { result = errors.Join(result, cleanup()) }()
		}
	default:
		return fmt.Errorf("STATION_BUILD_NETWORK must be none or bridge")
	}
	defer os.RemoveAll(filepath.Join(runBaseDir(), "etc", id))
	// PID 1 exits destroy its PID namespace, closing descendant log pipes.
	res, err := spawnContainer(rec, nil, logw, logw)
	if err != nil {
		return fmt.Errorf("RUN setup: %w", err)
	}
	defer unix.Close(res.PidFD)
	done := make(chan error, 1)
	go func() { done <- res.Cmd.Wait() }()
	select {
	case err = <-done:
	case <-ctx.Done():
		_ = res.Cmd.Process.Kill()
		<-done
		err = ctx.Err()
	}
	if cleanupErr := cgroupKill(id, 2*time.Second); cleanupErr != nil {
		return fmt.Errorf("RUN cleanup: %w", cleanupErr)
	}
	if err != nil {
		return fmt.Errorf("RUN: %w", err)
	}
	return nil
}

// Retire the old privileged chroot entrypoint. The cross-platform main
// dispatcher still calls these hooks.
func isBuildRunInit() bool { return false }
func runBuildInit()        { die("legacy build init disabled") }

func resolveContainerPath(workdir, path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return firstNonEmptyStr(workdir, "/")
	}
	resolved := filepath.Clean(filepath.FromSlash(path))
	if !filepath.IsAbs(resolved) {
		base := firstNonEmptyStr(strings.TrimSpace(workdir), "/")
		resolved = filepath.Clean(filepath.Join(filepath.FromSlash(base), resolved))
	}
	if !strings.HasPrefix(resolved, string(os.PathSeparator)) {
		resolved = string(os.PathSeparator) + strings.TrimPrefix(resolved, string(os.PathSeparator))
	}
	return resolved
}

func rootfsContainerPath(rootfs, containerPath string) string {
	rel := strings.TrimPrefix(filepath.Clean(filepath.FromSlash(containerPath)), string(os.PathSeparator))
	if rel == "." || rel == "" {
		return rootfs
	}
	return filepath.Join(rootfs, rel)
}

// ─── COPY helpers ─────────────────────────────────────────────────────────────

// resolveCopySrc returns the source root directory for a COPY instruction.
// For COPY --from=<stage> it is the stage rootfs, otherwise the build context.
func resolveCopySrc(ins DFInstruction, _ string, stageDirs map[string]string, contextDir string) (string, error) {
	if ins.FromStage == "" {
		return contextDir, nil
	}
	key := strings.ToLower(ins.FromStage)
	if dir, ok := stageDirs[key]; ok {
		return dir, nil
	}
	return "", fmt.Errorf("unknown stage %q in COPY --from", ins.FromStage)
}

// Source paths, globs and recursive copies share the same root and traversal
// rules as cache hashing. A symlink is copied as a link, never as host data.
func walkInputs(root *os.Root, patterns []string, local bool, visit func(string, string, os.FileInfo) error) error {
	var ignore *patternmatcher.PatternMatcher
	if local {
		var rules []string
		f, err := root.Open(".dockerignore")
		if err == nil {
			rules, err = ignorefile.ReadAll(f)
			f.Close()
			if err != nil {
				return err
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		// Protect repository metadata and Relay secrets even without ignore rules.
		rules = append(rules, ".git", ".relay", ".relay.json", ".env", ".env.local", ".relay_dockerignore_created")
		ignore, err = patternmatcher.New(rules)
		if err != nil {
			return err
		}
	}
	count := 0
	include := func(base, name string, info os.FileInfo) error {
		if ignore != nil {
			excluded, err := ignore.MatchesOrParentMatches(name)
			if err != nil {
				return err
			}
			if excluded {
				if info.IsDir() && !ignore.Exclusions() {
					return fs.SkipDir
				}
				return nil
			}
		}
		count++
		return visit(base, name, info)
	}

	for _, raw := range patterns {
		pattern := filepath.Clean(strings.TrimLeft(raw, "/"))
		if raw == "" || !filepath.IsLocal(pattern) {
			return fmt.Errorf("invalid COPY path %q", raw)
		}
		matches := []string{pattern}
		if strings.ContainsAny(pattern, "*?[") {
			var err error
			matches, err = fs.Glob(root.FS(), pattern)
			if err != nil {
				return err
			}
		}
		for _, base := range matches {
			// Never use a link as an alias to COPY an excluded directory.
			if local {
				for parent := filepath.Dir(base); parent != "."; parent = filepath.Dir(parent) {
					st, err := root.Lstat(parent)
					if err != nil {
						return err
					}
					if st.Mode()&os.ModeSymlink != 0 {
						return fmt.Errorf("COPY path crosses symlink %q", parent)
					}
				}
			}
			// WalkDir stats the root and would follow a top-level symlink.
			first, err := root.Lstat(base)
			if err != nil {
				return err
			}
			if first.Mode()&os.ModeSymlink != 0 {
				if err = include(base, base, first); err != nil {
					return err
				}
				continue
			}
			if err := fs.WalkDir(root.FS(), base, func(name string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				info, err := root.Lstat(name)
				if err != nil {
					return err
				}
				if !info.IsDir() && !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
					return fmt.Errorf("unsupported COPY input %q", name)
				}
				return include(base, name, info)
			}); err != nil {
				return err
			}
		}
	}
	if count == 0 {
		return fmt.Errorf("no COPY source matched")
	}
	return nil
}

func copyPaths(srcRoot string, srcs []string, stageDir, dest, destSpec string, local bool) error {
	src, err := os.OpenRoot(srcRoot)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenRoot(stageDir)
	if err != nil {
		return err
	}
	defer dst.Close()
	dest = filepath.Clean(strings.TrimPrefix(dest, "/"))
	spec := strings.TrimSpace(destSpec)
	asDir := len(srcs) > 1 || spec == "." || strings.HasSuffix(spec, "/")
	if st, err := dst.Stat(dest); err == nil && st.IsDir() {
		asDir = true
	}
	if len(srcs) == 1 && strings.ContainsAny(srcs[0], "*?[") {
		asDir = true
	}
	return walkInputs(src, srcs, local, func(base, name string, info os.FileInfo) error {
		rel, err := filepath.Rel(base, name)
		if err != nil {
			return err
		}
		target := filepath.Join(dest, rel)
		if info.IsDir() {
			return dst.MkdirAll(target, info.Mode().Perm())
		}
		if rel == "." && asDir {
			target = filepath.Join(dest, filepath.Base(name))
		}
		if err := dst.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return err
		}
		if st, err := dst.Lstat(target); err == nil && st.IsDir() {
			return fmt.Errorf("refusing to overwrite directory %q", target)
		}
		if err := dst.Remove(target); err != nil && !os.IsNotExist(err) {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := src.Readlink(name)
			if err != nil {
				return err
			}
			return dst.Symlink(link, target)
		}
		f, err := src.Open(name)
		if err != nil {
			return err
		}
		defer f.Close()
		out, err := dst.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
		if err != nil {
			return err
		}
		_, err = io.Copy(out, f)
		if err == nil {
			err = out.Chmod(info.Mode().Perm())
		}
		if closeErr := out.Close(); err == nil {
			err = closeErr
		}
		return err
	})
}

// stageCacheDir returns the on-disk directory for a cached stage rootfs.
func stageCacheDir(key string) string {
	return filepath.Join(stateBaseDir(), "stage-cache", key[:2], key)
}

// recordStageHash stores the cache key for a built stage so that downstream
// stages can include it in their own cache key computation.
func recordStageHash(idx int, stage DFStage, key string, stageHashes map[string]string) {
	stageHashes[fmt.Sprint(idx)] = key

	if stage.Name != "" {
		stageHashes[strings.ToLower(stage.Name)] = key
	}
}

func hashFilesForCache(h io.Writer, dir string, patterns []string, local bool) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return walkInputs(root, patterns, local, func(base, name string, info os.FileInfo) error {
		fmt.Fprintf(h, "%q:%q:%d:", base, name, info.Mode())
		switch {
		case info.IsDir():
			return nil
		case info.Mode()&os.ModeSymlink != 0:
			target, err := root.Readlink(name)
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "%q", target)
			return nil
		default:
			f, err := root.Open(name)
			if err != nil {
				return err
			}
			defer f.Close()
			digest := sha256.New()
			if _, err = io.Copy(digest, f); err != nil {
				return err
			}
			fmt.Fprintf(h, "%x", digest.Sum(nil))
			return nil
		}
	})
}

// stageInputHash computes a deterministic sha256 cache key for a Dockerfile
// stage. COPY sources are content-hashed; RUN/ENV/WORKDIR are string-hashed.
// Returns ("", false) if any input cannot be fully determined.
func stageInputHash(stage DFStage, contextDir string, stageDirs, stageHashes map[string]string) (string, bool) {
	h := sha256.New()
	scope, err := filepath.Abs(contextDir)
	if err != nil {
		return "", false
	}
	fmt.Fprintf(h, "isolated-v1:%q:%q:", scope, os.Getenv("STATION_BUILD_NETWORK"))
	if err = json.NewEncoder(h).Encode(stage); err != nil {
		return "", false
	}

	// Base layer
	baseKey := strings.ToLower(strings.TrimSpace(stage.Image))
	if _, ok := stageDirs[baseKey]; ok {
		// FROM <previous stage> — include that stage's own cache key
		prevHash, ok := stageHashes[baseKey]
		if !ok {
			return "", false // previous stage wasn't cached — skip cache
		}
		fmt.Fprintf(h, "from-stage:%s\n", prevHash)
	} else {
		// FROM <external image> — use the image reference as-is
		fmt.Fprintf(h, "from-image:%s\n", stage.Image)
	}

	for _, ins := range stage.Instructions {
		switch ins.Kind {
		case DFCopy:
			srcDir := contextDir
			if ins.FromStage != "" {
				key := strings.ToLower(strings.TrimSpace(ins.FromStage))
				prev, ok := stageDirs[key]
				if !ok {
					return "", false
				}
				srcDir = prev
			}
			if err := hashFilesForCache(h, srcDir, ins.Srcs, ins.FromStage == ""); err != nil {
				return "", false
			}
			fmt.Fprintf(h, "->%s\n", ins.Dest)
		case DFRun:
			fmt.Fprintf(h, "run:%s\n", ins.Shell)
			for _, m := range ins.RunMounts {
				fmt.Fprintf(h, "mount:%s:%s:%s\n", m.Type, m.Target, m.ID)
			}
		case DFEnv:
			fmt.Fprintf(h, "env:%s=%s\n", ins.EnvKey, ins.EnvVal)
		case DFWorkdir:
			fmt.Fprintf(h, "workdir:%s\n", ins.Path)
		case DFCmd, DFEntrypoint:
			for _, c := range ins.Cmd {
				fmt.Fprintf(h, "%s:%s\n", ins.Kind, c)
			}
		case DFExpose:
			fmt.Fprintf(h, "expose:%d\n", ins.Port)
		}
	}

	return fmt.Sprintf("%x", h.Sum(nil)), true
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
