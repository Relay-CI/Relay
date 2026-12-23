package main

// Persistent storage: where it lives, and how it moves there.
//
// Station used to keep everything under $TMPDIR/relay-native, which many hosts
// clear at boot. Named volumes, snapshots, pulled images and records now live
// in a persistent directory; writable layers, addresses and leases stay in
// STATION_RUN_DIR (umask_linux.go).
//
// A directory is in use for good once it holds layout.json. Until then an
// older directory with data stays active, so an upgrade never starts with
// empty databases. See migrateStorage for the move.

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	storageLayoutVersion = 1
	layoutFile           = "layout.json"
	stagingDir           = ".migration"
)

// persistentDirs identify a directory that holds data worth keeping.
var persistentDirs = []string{"volumes", "snapshots", "containers", "proxies", "oci-cache", "workdirs"}

// ephemeralEntries are locks, leases and unfinished work. Everything else is
// copied, including names this version does not know.
var ephemeralEntries = map[string]bool{
	"run": true, "daemon.lock": true, "proxy-locks": true, "builds": true, "build-overlays": true, "build-layers": true,
	"daemon-builds": true, "build-contexts": true, "station-builds": true, "runtime-builds": true,
	stagingDir: true, layoutFile: true,
}

type storageLayout struct {
	Version      int       `json:"version"`
	Created      time.Time `json:"created"`
	MigratedFrom string    `json:"migrated_from,omitempty"`
	Files        int       `json:"files,omitempty"`
	Bytes        int64     `json:"bytes,omitempty"`
}

func readLayout(dir string) (*storageLayout, error) {
	data, err := os.ReadFile(filepath.Join(dir, layoutFile))
	if err != nil {
		return nil, err
	}
	var l storageLayout
	if err := json.Unmarshal(data, &l); err != nil || l.Version < 1 {
		return nil, fmt.Errorf("invalid %s in %s", layoutFile, dir)
	}
	return &l, nil
}

func hasStationData(dir string) bool {
	for _, name := range persistentDirs {
		if entries, _ := os.ReadDir(filepath.Join(dir, name)); len(entries) > 0 {
			return true
		}
	}
	return false
}

// legacyStateDir returns the pre-1 directory if it still holds data. /tmp is
// writable by everyone, so a directory of another user is never adopted.
func legacyStateDir() string {
	dirs := []string{filepath.Join(os.TempDir(), "relay-native")}
	if runtime.GOOS != "windows" && dirs[0] != "/tmp/relay-native" {
		dirs = append(dirs, "/tmp/relay-native")
	}
	for _, dir := range dirs {
		if info, err := os.Lstat(dir); err == nil && info.IsDir() && ownedByCaller(info) && hasStationData(dir) {
			return dir
		}
	}
	return ""
}

// resolveStateDir picks the directory in use. relayd has the same rule in
// stationStateBaseDir; change both.
func resolveStateDir() string {
	if d := strings.TrimSpace(os.Getenv("STATION_STATE_DIR")); d != "" {
		return d
	}
	target := defaultStateDir()
	if _, err := os.Stat(filepath.Join(target, layoutFile)); err == nil {
		return target
	}
	if legacy := legacyStateDir(); legacy != "" {
		return legacy
	}
	return target
}

// writeLayout marks dir as in use and refuses a layout this version cannot read.
func writeLayout(dir string) error {
	l, err := readLayout(dir)
	if err == nil {
		if l.Version > storageLayoutVersion {
			return fmt.Errorf("%s uses storage layout %d; this Station supports %d, upgrade Station", dir, l.Version, storageLayoutVersion)
		}
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	return saveDurable(filepath.Join(dir, layoutFile), storageLayout{Version: storageLayoutVersion, Created: time.Now().UTC()})
}

func saveDurable(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err == nil {
		err = syncDir(filepath.Dir(path))
	}
	return err
}

// ─── migration ────────────────────────────────────────────────────────────────
//
// target/.migration holds journal.json, manifest.jsonl and data/. Steps:
//
//  1. copy the source into data/, hashing what is read;
//  2. check that the source did not change, then read every copy back from
//     disk and compare hash and metadata;
//  3. rewrite absolute paths in container and proxy records, which would
//     otherwise start a database on the old volume;
//  4. flush, move the entries of data/ into target, write layout.json.
//
// The source stays active and untouched until layout.json exists, so an
// interruption at any point is repaired by running the migration again.
// Finished files are not copied twice.

type migrationJournal struct {
	Version int       `json:"version"`
	Source  string    `json:"source"`
	Phase   string    `json:"phase"` // copying | committing
	Moves   []string  `json:"moves,omitempty"`
	Started time.Time `json:"started"`
}

// manifestEntry describes one source file as it was when it was read.
type manifestEntry struct {
	Path  string `json:"p"`
	Size  int64  `json:"s"`
	MTime int64  `json:"m"`
	CTime int64  `json:"c"`
	Inode uint64 `json:"i"`
	Hash  string `json:"h"`
}

// sourceEntry is one node of the source tree.
type sourceEntry struct {
	rel  string
	info fs.FileInfo
	link string // symlink target
	meta fileMeta
}

func (e sourceEntry) identity(hash string) manifestEntry {
	return manifestEntry{Path: e.rel, Size: e.info.Size(), MTime: e.info.ModTime().UnixNano(), CTime: e.meta.ctime, Inode: e.meta.inode, Hash: hash}
}

var errWorkloadsRunning = errors.New("workloads are running")

// migrationStep lets tests interrupt a migration at a named point.
var migrationStep = func(string) error { return nil }

func scanSource(src string) ([]sourceEntry, int64, error) {
	var out []sourceEntry
	var total int64
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil || rel == "." {
			return err
		}
		if !strings.ContainsRune(rel, filepath.Separator) && ephemeralEntries[rel] {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode()&(fs.ModeSocket|fs.ModeNamedPipe) != 0 {
			return nil // recreated by the program that owns it
		}
		e := sourceEntry{rel: rel, info: info, meta: readMeta(path, info)}
		if info.Mode()&fs.ModeSymlink != 0 {
			if e.link, err = os.Readlink(path); err != nil {
				return err
			}
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		out = append(out, e)
		return nil
	})
	return out, total, err
}

// isStateRecord reports files that step 3 changes.
func isStateRecord(rel string) bool {
	p := strings.Split(filepath.ToSlash(rel), "/")
	return len(p) == 3 && (p[0] == "containers" && p[2] == "config.json" || p[0] == "proxies" && p[2] == "proxy.json")
}

func pathInside(path, parent string) bool {
	rel, err := filepath.Rel(parent, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// migrateStorage moves the state in src to dst. The caller holds the daemon
// lock of src. The source is kept.
func migrateStorage(src, dst string, logf func(string, ...any)) (*storageLayout, error) {
	src, dst = filepath.Clean(src), filepath.Clean(dst)
	if pathInside(src, dst) || pathInside(dst, src) {
		return nil, fmt.Errorf("source %s and target %s overlap", src, dst)
	}
	if l, err := readLayout(dst); err == nil {
		if l.MigratedFrom == src {
			return l, nil
		}
		return nil, fmt.Errorf("%s is already in use; not merging %s into it", dst, src)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if live := runningWorkloads(src); len(live) > 0 {
		return nil, fmt.Errorf("%w: %s", errWorkloadsRunning, strings.Join(live, ", "))
	}
	work := filepath.Join(dst, stagingDir)
	data := filepath.Join(work, "data")
	if err := os.MkdirAll(data, 0700); err != nil {
		return nil, err
	}
	unlock, err := lockFile(filepath.Join(work, "lock"))
	if err != nil {
		return nil, fmt.Errorf("another migration is running: %w", err)
	}
	unlock = sync.OnceFunc(unlock)
	defer unlock()

	journalPath := filepath.Join(work, "journal.json")
	j := migrationJournal{Version: storageLayoutVersion, Source: src, Phase: "copying", Started: time.Now().UTC()}
	if raw, err := os.ReadFile(journalPath); err == nil {
		var old migrationJournal
		if json.Unmarshal(raw, &old) != nil || old.Version != storageLayoutVersion {
			return nil, fmt.Errorf("unreadable migration journal %s", journalPath)
		}
		if old.Source != src {
			return nil, fmt.Errorf("an unfinished migration from %s exists in %s", old.Source, work)
		}
		// Take back a partial commit: the source may have been used since.
		for _, name := range old.Moves {
			if _, err := os.Lstat(filepath.Join(dst, name)); err != nil {
				continue
			}
			if err := os.Rename(filepath.Join(dst, name), filepath.Join(data, name)); err != nil {
				return nil, fmt.Errorf("resume: %w", err)
			}
		}
		j.Started = old.Started
		logf("resuming the migration started %s", old.Started.Format(time.RFC3339))
	}
	if hasStationData(dst) {
		return nil, fmt.Errorf("both %s and %s hold Station data; set STATION_STATE_DIR to the one to use", src, dst)
	}
	if err := saveDurable(journalPath, j); err != nil {
		return nil, err
	}

	entries, total, err := scanSource(src)
	if err != nil {
		return nil, err
	}
	manifestPath := filepath.Join(work, "manifest.jsonl")
	manifest := readManifest(manifestPath)
	var staged int64
	for _, e := range entries {
		if m, ok := manifest[e.rel]; ok && m == e.identity(m.Hash) {
			staged += e.info.Size()
		}
	}
	if free, ok := freeBytes(dst); ok && free < uint64(total-staged)+uint64(total)/20 {
		return nil, fmt.Errorf("not enough space in %s: %d MiB needed, %d MiB free", dst, (total-staged+total/20)>>20, free>>20)
	}
	logf("copying %d entries (%d MiB) from %s to %s", len(entries), total>>20, src, dst)
	if err := copyEntries(src, data, entries, manifest, manifestPath); err != nil {
		return nil, fmt.Errorf("copy: %w", err)
	}
	if err := migrationStep("copied"); err != nil {
		return nil, err
	}

	logf("verifying the copy")
	if err := syncTree(data); err != nil {
		return nil, err
	}
	again, _, err := scanSource(src)
	if err != nil {
		return nil, err
	}
	if changed := changedEntry(entries, again); changed != "" {
		return nil, fmt.Errorf("%s changed during the copy; stop everything that uses it and run the migration again", changed)
	}
	if err := verifyCopy(data, entries, manifest); err != nil {
		return nil, err
	}
	if live := runningWorkloads(src); len(live) > 0 {
		return nil, fmt.Errorf("%w: %s", errWorkloadsRunning, strings.Join(live, ", "))
	}
	for _, e := range entries {
		if isStateRecord(e.rel) && e.info.Mode().IsRegular() {
			if err := rewriteRecord(filepath.Join(data, e.rel), src, dst); err != nil {
				return nil, fmt.Errorf("%s: %w", e.rel, err)
			}
		}
	}

	top, err := os.ReadDir(data)
	if err != nil {
		return nil, err
	}
	j.Phase = "committing"
	for _, d := range top {
		j.Moves = append(j.Moves, d.Name())
	}
	if err := syncTree(data); err != nil {
		return nil, err
	}
	if err := saveDurable(journalPath, j); err != nil {
		return nil, err
	}
	for _, name := range j.Moves {
		if err := migrationStep("commit " + name); err != nil {
			return nil, err
		}
		if err := os.Rename(filepath.Join(data, name), filepath.Join(dst, name)); err != nil {
			return nil, fmt.Errorf("commit: %w", err)
		}
	}
	if err := syncDir(dst); err != nil {
		return nil, err
	}
	if err := migrationStep("moved"); err != nil {
		return nil, err
	}
	l := &storageLayout{Version: storageLayoutVersion, Created: time.Now().UTC(), MigratedFrom: src, Files: len(entries), Bytes: total}
	if err := saveDurable(filepath.Join(dst, layoutFile), l); err != nil {
		return nil, err
	}
	unlock() // Windows cannot delete an open file
	_ = os.RemoveAll(work)
	logf("storage is now %s; the original is kept in %s", dst, src)
	return l, nil
}

func readManifest(path string) map[string]manifestEntry {
	out := map[string]manifestEntry{}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var m manifestEntry
		// The last line may be torn. Its file is then copied again.
		if json.Unmarshal(sc.Bytes(), &m) == nil && m.Path != "" {
			out[m.Path] = m
		}
	}
	return out
}

func copyEntries(src, data string, entries []sourceEntry, manifest map[string]manifestEntry, manifestPath string) error {
	mf, err := os.OpenFile(manifestPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer mf.Close()
	_, _ = mf.WriteString("\n") // ends a torn line

	wanted := make(map[string]bool, len(entries))
	for _, e := range entries {
		wanted[e.rel] = true
	}
	// Remove what an interrupted run copied and the source no longer has.
	err = filepath.WalkDir(data, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == data {
			return err
		}
		rel, _ := filepath.Rel(data, path)
		if wanted[rel] {
			return nil
		}
		if err := os.RemoveAll(path); err != nil {
			return err
		}
		if d.IsDir() {
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		return err
	}

	links := map[[2]uint64]string{} // hard-linked inode → first copy
	for _, e := range entries {
		if err := migrationStep("copy " + filepath.ToSlash(e.rel)); err != nil {
			return err
		}
		to := filepath.Join(data, e.rel)
		have, statErr := os.Lstat(to)
		if e.info.IsDir() {
			if statErr == nil && !have.IsDir() {
				if err := os.RemoveAll(to); err != nil {
					return err
				}
			}
			if err := os.MkdirAll(to, 0700); err != nil {
				return err
			}
			if err := os.Chmod(to, 0700); err != nil { // writable until its contents are in
				return err
			}
			continue
		}
		known, seen := manifest[e.rel]
		regular := e.info.Mode().IsRegular()
		if regular && e.meta.links > 1 {
			if first, ok := links[[2]uint64{e.meta.dev, e.meta.inode}]; ok {
				if err := os.RemoveAll(to); err != nil {
					return err
				}
				if err := os.Link(filepath.Join(data, first), to); err != nil {
					return err
				}
				m := e.identity(manifest[first].Hash)
				manifest[e.rel] = m
				if err := appendManifest(mf, m); err != nil {
					return err
				}
				continue
			}
			links[[2]uint64{e.meta.dev, e.meta.inode}] = e.rel
		}
		if regular && seen && known == e.identity(known.Hash) && statErr == nil && have.Mode().IsRegular() && have.Size() == e.info.Size() && !isStateRecord(e.rel) {
			continue
		}
		if err := os.RemoveAll(to); err != nil {
			return err
		}
		from := filepath.Join(src, e.rel)
		switch {
		case regular:
			hash, err := copyHashed(from, to)
			if err != nil {
				return err
			}
			if err := applyMeta(from, to, e); err != nil {
				return err
			}
			m := e.identity(hash)
			manifest[e.rel] = m
			if err := appendManifest(mf, m); err != nil {
				return err
			}
		case e.info.Mode()&fs.ModeSymlink != 0:
			if err := os.Symlink(e.link, to); err != nil {
				return err
			}
			if err := applyMeta(from, to, e); err != nil {
				return err
			}
		default:
			if err := copySpecial(to, e); err != nil {
				return fmt.Errorf("%s: %w", e.rel, err)
			}
			if err := applyMeta(from, to, e); err != nil {
				return err
			}
		}
	}
	// Directory modes and times last, children before parents.
	for i := len(entries) - 1; i >= 0; i-- {
		if e := entries[i]; e.info.IsDir() {
			if err := applyMeta(filepath.Join(src, e.rel), filepath.Join(data, e.rel), e); err != nil {
				return err
			}
		}
	}
	return nil
}

func appendManifest(f *os.File, m manifestEntry) error {
	line, err := json.Marshal(m)
	if err == nil {
		_, err = f.Write(append(line, '\n'))
	}
	return err
}

func copyHashed(from, to string) (string, error) {
	in, err := os.Open(from)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.CopyBuffer(struct{ io.Writer }{io.MultiWriter(out, h)}, struct{ io.Reader }{in}, make([]byte, 1<<20))
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	return hex.EncodeToString(h.Sum(nil)), err
}

func changedEntry(before, after []sourceEntry) string {
	for i := range before {
		if i >= len(after) || before[i].rel != after[i].rel {
			return before[i].rel
		}
		a, b := before[i], after[i]
		if a.info.Mode() != b.info.Mode() || a.link != b.link || !a.info.IsDir() && a.identity("") != b.identity("") {
			return a.rel
		}
	}
	if len(after) > len(before) {
		return after[len(before)].rel
	}
	return ""
}

func verifyCopy(data string, entries []sourceEntry, manifest map[string]manifestEntry) error {
	for _, e := range entries {
		path := filepath.Join(data, e.rel)
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("verify: %w", err)
		}
		if info.Mode() != e.info.Mode() || !sameOwner(readMeta(path, info), e.meta) {
			return fmt.Errorf("verify %s: metadata differs", e.rel)
		}
		if e.link != "" {
			if link, err := os.Readlink(path); err != nil || link != e.link {
				return fmt.Errorf("verify %s: link differs", e.rel)
			}
		}
		if !info.Mode().IsRegular() {
			continue
		}
		hash, err := hashFile(path)
		if err != nil {
			return fmt.Errorf("verify: %w", err)
		}
		if info.Size() != e.info.Size() || hash != manifest[e.rel].Hash {
			_ = os.Remove(path) // copied again by the next run
			return fmt.Errorf("verify %s: contents differ from the original", e.rel)
		}
	}
	return nil
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	dropCache(f) // read what is on disk, not what was just written
	h := sha256.New()
	_, err = io.CopyBuffer(struct{ io.Writer }{h}, struct{ io.Reader }{f}, make([]byte, 1<<20))
	return hex.EncodeToString(h.Sum(nil)), err
}

// rewriteRecord replaces the old state directory in the host paths of a
// container or proxy record.
func rewriteRecord(path, src, dst string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var rec map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&rec); err != nil {
		return nil // Station ignores unreadable records as well
	}
	sep := string(filepath.Separator)
	move := func(v any) any {
		if s, ok := v.(string); ok && (s == src || strings.HasPrefix(s, src+sep)) {
			return dst + s[len(src):]
		}
		return v
	}
	for _, key := range []string{"dir", "work_dir", "journal"} {
		if v, ok := rec[key]; ok {
			rec[key] = move(v)
		}
	}
	if volumes, ok := rec["volumes"].([]any); ok {
		for i := range volumes {
			volumes[i] = move(volumes[i])
		}
	}
	// Derived from the volumes, so it can hold several paths.
	if env, ok := rec["env"].(map[string]any); ok {
		if s, ok := env["CONTAINER_VOLUMES"].(string); ok {
			env["CONTAINER_VOLUMES"] = strings.ReplaceAll(s, src+sep, dst+sep)
		}
	}
	out, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return os.WriteFile(path, out, 0600) // keeps owner and mode
}

// ─── command ──────────────────────────────────────────────────────────────────

type storageStatus struct {
	StateDir     string   `json:"state_dir"`
	DefaultDir   string   `json:"default_dir"`
	Version      int      `json:"version,omitempty"`
	MigratedFrom string   `json:"migrated_from,omitempty"`
	Pending      string   `json:"pending_migration_from,omitempty"`
	Interrupted  bool     `json:"interrupted,omitempty"`
	Running      []string `json:"running,omitempty"`
}

func currentStorage() storageStatus {
	st := storageStatus{StateDir: resolveStateDir(), DefaultDir: defaultStateDir()}
	if l, err := readLayout(st.StateDir); err == nil {
		st.Version, st.MigratedFrom = l.Version, l.MigratedFrom
	} else if legacy := legacyStateDir(); legacy != "" {
		st.Pending = legacy
		st.Running = runningWorkloads(legacy)
	}
	target := st.DefaultDir
	if d := strings.TrimSpace(os.Getenv("STATION_STATE_DIR")); d != "" {
		target = d
	}
	_, err := os.Stat(filepath.Join(target, stagingDir, "journal.json"))
	st.Interrupted = err == nil && st.Version == 0
	return st
}

func storageUsage() {
	die("usage: station storage status [--json] | path | migrate [--stop] [--auto] [--from=DIR] | cleanup --yes")
}

func cmdStorage(args []string) {
	if len(args) == 0 {
		storageUsage()
	}
	flags := args[1:]
	from := ""
	for _, a := range flags {
		if v, ok := strings.CutPrefix(a, "--from="); ok {
			from = v
		} else if !slices.Contains([]string{"--json", "--stop", "--auto", "--yes"}, a) {
			storageUsage()
		}
	}
	logf := func(format string, v ...any) { fmt.Printf(format+"\n", v...) }
	switch args[0] {
	case "path":
		fmt.Println(resolveStateDir())
	case "status":
		st := currentStorage()
		if slices.Contains(flags, "--json") {
			_ = json.NewEncoder(os.Stdout).Encode(st)
			return
		}
		fmt.Printf("in use:   %s (layout %d)\n", st.StateDir, st.Version)
		if st.MigratedFrom != "" {
			fmt.Printf("moved from %s; delete the original with: station storage cleanup --yes\n", st.MigratedFrom)
		}
		if st.Pending != "" {
			fmt.Printf("pending:  data in %s is not on persistent storage yet; run: station storage migrate --stop\n", st.Pending)
		}
		if st.Interrupted {
			fmt.Println("an interrupted migration will continue from where it stopped")
		}
		if len(st.Running) > 0 {
			fmt.Printf("running:  %s\n", strings.Join(st.Running, ", "))
		}
	case "migrate":
		auto := slices.Contains(flags, "--auto")
		target := defaultStateDir()
		if d := strings.TrimSpace(os.Getenv("STATION_STATE_DIR")); d != "" {
			target = d
		}
		if l, err := readLayout(target); err == nil {
			fmt.Printf("nothing to do: %s is in use (layout %d)\n", target, l.Version)
			return
		}
		if from == "" {
			from = legacyStateDir()
		}
		if from == "" {
			err := os.MkdirAll(target, 0700)
			if err == nil {
				err = writeLayout(target) // from here on the old location is never used
			}
			if err != nil {
				die("%v", err)
			}
			fmt.Printf("nothing to migrate: using %s\n", target)
			return
		}
		if auto && len(runningWorkloads(from)) > 0 {
			fmt.Printf("not migrated: workloads are running from %s\n", from)
			return
		}
		if slices.Contains(flags, "--stop") {
			if err := stopWorkloads(from, logf); err != nil {
				die("%v", err)
			}
		}
		unlock, err := lockFile(filepath.Join(from, "daemon.lock"))
		if err != nil {
			die("the Station daemon is using %s; stop it first, or add --stop", from)
		}
		defer unlock()
		if err := releaseHostNetwork(from); err != nil {
			die("release networks of %s: %v", from, err)
		}
		if _, err := migrateStorage(from, target, logf); err != nil {
			die("migrate: %v\nThe original data in %s is unchanged and still in use. Run the command again to continue.", err, from)
		}
		fmt.Println("start the Station daemon (or relayd on Windows) to run the workloads again")
	case "cleanup":
		dir := resolveStateDir()
		l, err := readLayout(dir)
		if err != nil || l.MigratedFrom == "" {
			die("no completed migration recorded in %s", dir)
		}
		info, err := os.Lstat(l.MigratedFrom)
		if os.IsNotExist(err) {
			fmt.Println("the original is already gone")
			return
		}
		if err != nil || !info.IsDir() || !ownedByCaller(info) {
			die("refusing to delete %s", l.MigratedFrom)
		}
		if live := runningWorkloads(l.MigratedFrom); len(live) > 0 {
			die("still in use by: %s", strings.Join(live, ", "))
		}
		if !slices.Contains(flags, "--yes") {
			die("this permanently deletes %s; add --yes to confirm", l.MigratedFrom)
		}
		if err := os.RemoveAll(l.MigratedFrom); err != nil {
			die("cleanup: %v", err)
		}
		fmt.Println("deleted", l.MigratedFrom)
	default:
		storageUsage()
	}
}

// recordsIn reads the container records of any state directory.
func recordsIn(dir string) []*ContainerRecord {
	matches, _ := filepath.Glob(filepath.Join(dir, "containers", "*", "config.json"))
	sort.Strings(matches)
	var out []*ContainerRecord
	for _, m := range matches {
		var rec ContainerRecord
		if raw, err := os.ReadFile(m); err == nil && json.Unmarshal(raw, &rec) == nil && rec.ID == filepath.Base(filepath.Dir(m)) {
			out = append(out, &rec)
		}
	}
	return out
}
