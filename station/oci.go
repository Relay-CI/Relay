package main

// OCI image puller — downloads base images from Docker Hub (or any OCI registry)
// without Docker. Used by the Dockerfile builder to provide FROM base layers.
//
// Flow:
//  1. GET token from auth.docker.io (public images need an anonymous bearer token)
//  2. GET /v2/<name>/manifests/<tag>  → manifest JSON
//  3. For each layer digest, GET /v2/<name>/blobs/<digest> → gzipped tar
//  4. Extract each layer in order, applying whiteout (.wh.) deletions
//  5. Save the final rootfs to a cache directory so repeated builds are instant
//
// Supported registries: Docker Hub (docker.io), ghcr.io, any OCI-compliant registry.
// Multi-arch manifests: automatically selects the native Linux architecture.

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Bound concurrent registry traffic across builds in this process. Cached
// images are immutable after publication and don't need a download slot.
var ociPullSlot = make(chan struct{}, 1)

// ─── types ────────────────────────────────────────────────────────────────────

type ociManifest struct {
	SchemaVersion int    `json:"schemaVersion"`
	MediaType     string `json:"mediaType"`
	// v2 schema 2
	Config *ociDescriptor   `json:"config,omitempty"`
	Layers []*ociDescriptor `json:"layers,omitempty"`
	// OCI image index (multi-arch)
	Manifests []*ociIndexEntry `json:"manifests,omitempty"`
}

type ociDescriptor struct {
	MediaType string `json:"mediaType"`
	Size      int64  `json:"size"`
	Digest    string `json:"digest"`
}

type ociIndexEntry struct {
	MediaType string      `json:"mediaType"`
	Size      int64       `json:"size"`
	Digest    string      `json:"digest"`
	Platform  ociPlatform `json:"platform"`
}

type ociPlatform struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
}

type ociConfig struct {
	Config struct {
		User         string              `json:"User"`
		Cmd          []string            `json:"Cmd"`
		Entrypoint   []string            `json:"Entrypoint"`
		Env          []string            `json:"Env"`
		ExposedPorts map[string]struct{} `json:"ExposedPorts"`
		WorkingDir   string              `json:"WorkingDir"`
	} `json:"config"`
}

// ─── cache ────────────────────────────────────────────────────────────────────

func ociCacheDir() string {
	return filepath.Join(stateBaseDir(), "oci-cache")
}

// ociImageCacheDir returns the rootfs cache dir for a parsed image ref.
// e.g. "node:22" → .../oci-cache/node__22/rootfs
func ociImageCacheDir(image string) string {
	safe := fmt.Sprintf("ref-%x", sha256.Sum256([]byte(runtime.GOARCH+"\x00"+image)))
	return filepath.Join(ociCacheDir(), safe)
}

func ociRootfsDir(image string) string {
	return filepath.Join(ociImageCacheDir(image), "rootfs")
}

func ociManifestCacheFile(image string) string {
	return filepath.Join(ociImageCacheDir(image), "manifest.json")
}

func ociConfigCacheFile(image string) string {
	return filepath.Join(ociImageCacheDir(image), "config.json")
}

// ociImageCached returns true if the image rootfs is already on disk.
func ociImageCached(image string) bool {
	_, err := os.Stat(ociRootfsDir(image))
	return err == nil
}

// ─── registry client ─────────────────────────────────────────────────────────

type ociClient struct {
	indexSeen bool
	registry  string // e.g. "registry-1.docker.io"
	repo      string // e.g. "library/node"
	tag       string // e.g. "22"
	token     string
	http      *http.Client
}

// newOCIClient parses an image reference and creates an authenticated client.
func newOCIClient(ctx context.Context, image string) (*ociClient, error) {
	registry, repo, tag := parseImageRef(image)
	c := &ociClient{
		registry: registry,
		repo:     repo,
		tag:      tag,
		http:     &http.Client{Timeout: 5 * time.Minute},
	}
	if err := c.fetchToken(ctx); err != nil {
		return nil, fmt.Errorf("auth %s: %w", image, err)
	}
	return c, nil
}

// parseImageRef splits "node:22", "ubuntu:22.04", "ghcr.io/foo/bar:latest" etc.
func parseImageRef(image string) (registry, repo, tag string) {
	tag = "latest"
	if ref, d, ok := strings.Cut(image, "@"); ok {
		image, tag = ref, d
		if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
			image = image[:i]
		}
	} else if idx := strings.LastIndex(image, ":"); idx > 0 && !strings.Contains(image[idx:], "/") {
		tag = image[idx+1:]
		image = image[:idx]
	}
	// Check if there's a registry host (contains a dot or colon before first slash)
	parts := strings.SplitN(image, "/", 2)
	if len(parts) == 2 && (strings.Contains(parts[0], ".") || strings.Contains(parts[0], ":")) {
		registry = parts[0]
		repo = parts[1]
	} else {
		registry = "registry-1.docker.io"
		if len(parts) == 1 {
			// Official image like "node", "python" → library/node
			repo = "library/" + image
		} else {
			repo = image
		}
	}
	return
}

// fetchToken gets an anonymous bearer token from Docker Hub auth service.
// For private registries without this auth endpoint the token stays empty
// and requests are sent unauthenticated (works for public ghcr.io images).
func (c *ociClient) fetchToken(ctx context.Context) error {
	if c.registry != "registry-1.docker.io" {
		// Try Docker-compatible token endpoint; skip if unavailable.
		return nil
	}
	authURL := fmt.Sprintf(
		"https://auth.docker.io/token?service=registry.docker.io&scope=repository:%s:pull",
		url.QueryEscape(c.repo),
	)
	req, err := http.NewRequestWithContext(ctx, "GET", authURL, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("token request: HTTP %d", resp.StatusCode)
	}
	var tok struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil {
		return err
	}
	c.token = tok.Token
	return nil
}

func (c *ociClient) getContext(ctx context.Context, path string, accepts ...string) (*http.Response, error) {
	u := fmt.Sprintf("https://%s%s", c.registry, path)
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	for _, a := range accepts {
		req.Header.Add("Accept", a)
	}
	return c.http.Do(req)
}

// ─── pull ─────────────────────────────────────────────────────────────────────

// PullImage downloads the image and extracts it to the cache. Returns the rootfs
// directory and a BuildManifest with CMD/env/port from the image config.
// If the image is already cached, it returns immediately.
//
// Pull is serialised by ociPullSlot to prevent two concurrent builds from
// corrupting the shared cache when they both pull the same base image.
// On failure the partial rootfs is removed so subsequent calls retry cleanly.
func PullImage(image string, logf func(string, ...any)) (string, *BuildManifest, error) {
	return pullImage(context.Background(), image, logf)
}

func pullImage(ctx context.Context, image string, logf func(string, ...any)) (rootfs string, manifest *BuildManifest, err error) {
	if _, digest, ok := strings.Cut(image, "@"); ok && !validDigest(digest) {
		return "", nil, fmt.Errorf("invalid image digest")
	}
	rootfs = ociRootfsDir(image)

	cached := ociImageCached(image)
	if !cached {
		select {
		case ociPullSlot <- struct{}{}:
			defer func() { <-ociPullSlot }()
		case <-ctx.Done():
			return "", nil, ctx.Err()
		}
		cached = ociImageCached(image)
	}
	if cached {
		logf("image %s: cached", image)
		manifest, err = loadManifest(rootfs)
		if err != nil {
			return "", nil, fmt.Errorf("invalid cached image metadata: %w", err)
		}
		return rootfs, manifest, nil
	}

	logf("pulling %s ...", image)

	// Publish only complete trees. Concurrent pulls use independent scratch space.
	final := rootfs
	if err = os.MkdirAll(filepath.Dir(final), 0700); err != nil {
		return "", nil, err
	}
	staging, err := os.MkdirTemp(filepath.Dir(final), ".pull-")
	if err != nil {
		return "", nil, err
	}
	defer os.RemoveAll(staging)
	rootfs = staging

	client, err := newOCIClient(ctx, image)
	if err != nil {
		return "", nil, err
	}

	mf, err := client.fetchManifest(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("manifest: %w", err)
	}

	if err := os.MkdirAll(rootfs, 0755); err != nil {
		return "", nil, err
	}

	logf("image %s: %d layer(s)", image, len(mf.Layers))
	cfg, err := client.pullLayers(ctx, mf, rootfs, logf)
	if err != nil {
		return "", nil, err
	}

	manifest = &BuildManifest{Env: map[string]string{}}
	manifest.Cmd = cfg.Config.Cmd
	manifest.Entrypoint = cfg.Config.Entrypoint
	manifest.User = cfg.Config.User
	manifest.WorkDir = cfg.Config.WorkingDir
	for _, e := range cfg.Config.Env {
		k, v := parseEnv(e)
		manifest.Env[k] = v
	}
	for port := range cfg.Config.ExposedPorts {
		fmt.Sscanf(strings.Split(port, "/")[0], "%d", &manifest.Port)
		break
	}

	// Save manifest alongside rootfs so cached loads work.
	if err = saveManifest(rootfs, manifest); err != nil {
		return "", nil, err
	}
	// Save raw manifest for diagnostics.
	if raw, _ := json.MarshalIndent(mf, "", "  "); raw != nil {
		_ = os.WriteFile(ociManifestCacheFile(image), raw, 0644)
	}

	if err = os.Chmod(rootfs, 0755); err != nil {
		return "", nil, err
	}
	if err = os.Rename(rootfs, final); err != nil {
		// ociPullSlot only covers this process. Every image build is a process of
		// its own, so another one may have published the same image meanwhile.
		if !ociImageCached(image) {
			return "", nil, err
		}
		if manifest, err = loadManifest(final); err != nil {
			return "", nil, fmt.Errorf("invalid cached image metadata: %w", err)
		}
	}
	rootfs = final
	_ = atomicWriteFile(filepath.Join(filepath.Dir(final), "reference"), []byte(image), 0600)
	logf("image %s: ready at %s", image, rootfs)
	return rootfs, manifest, nil
}

// fetchManifest retrieves the image manifest. Handles multi-arch image indexes
// by selecting the native Linux entry automatically.
func (c *ociClient) fetchManifest(ctx context.Context) (*ociManifest, error) {
	path := fmt.Sprintf("/v2/%s/manifests/%s", c.repo, c.tag)
	resp, err := c.getContext(ctx, path,
		"application/vnd.docker.distribution.manifest.v2+json",
		"application/vnd.oci.image.manifest.v1+json",
		"application/vnd.docker.distribution.manifest.list.v2+json",
		"application/vnd.oci.image.index.v1+json",
	)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
	}

	var mf ociManifest
	expected := ""
	if strings.HasPrefix(c.tag, "sha256:") {
		expected = c.tag
	}
	if err := decodeDescriptor(resp.Body, expected, &mf); err != nil {
		return nil, err
	}

	// Multi-arch index: find the native Linux entry and recurse.
	if len(mf.Manifests) > 0 {
		for _, entry := range mf.Manifests {
			if entry != nil && entry.Platform.OS == "linux" && entry.Platform.Architecture == runtime.GOARCH {
				if !validDigest(entry.Digest) || c.indexSeen {
					return nil, fmt.Errorf("invalid or nested OCI index")
				}
				c.indexSeen = true
				c.tag = entry.Digest
				return c.fetchManifest(ctx)
			}
		}
		return nil, fmt.Errorf("no linux/%s manifest in image index", runtime.GOARCH)
	}

	if mf.SchemaVersion != 2 || mf.Config == nil || !validDigest(mf.Config.Digest) {
		return nil, fmt.Errorf("invalid OCI image manifest")
	}
	return &mf, nil
}

// fetchConfig retrieves and parses the image config blob.
func (c *ociClient) fetchConfig(ctx context.Context, digest string) (*ociConfig, error) {
	path := fmt.Sprintf("/v2/%s/blobs/%s", c.repo, digest)
	resp, err := c.getContext(ctx, path)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("config blob: HTTP %d", resp.StatusCode)
	}
	var cfg ociConfig
	return &cfg, decodeDescriptor(resp.Body, digest, &cfg)
}

// Fetch the config and up to three distinct blobs concurrently. Only the
// caller extracts files, in manifest order, including repeated layers.
// A failed pull cancels outstanding requests before removing its staging tree.
func (c *ociClient) pullLayers(parent context.Context, mf *ociManifest, rootfs string, logf func(string, ...any)) (*ociConfig, error) {
	type blob struct {
		digest, path string
		ready        chan struct{}
	}
	blobs := make(map[string]*blob)
	jobs := make(chan *blob, len(mf.Layers))
	for _, layer := range mf.Layers {
		if layer == nil || !validDigest(layer.Digest) {
			return nil, fmt.Errorf("invalid layer descriptor")
		}
		if blobs[layer.Digest] != nil {
			continue
		}
		b := &blob{digest: layer.Digest, path: filepath.Join(ociCacheDir(), "layers", layer.Digest[7:]), ready: make(chan struct{})}
		blobs[b.digest] = b
		jobs <- b
	}
	close(jobs)
	ctx, cancel := context.WithCancelCause(parent)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel(nil)
	var cfg *ociConfig
	var cfgErr error
	configReady := make(chan struct{})
	wg.Go(func() {
		cfg, cfgErr = c.fetchConfig(ctx, mf.Config.Digest)
		if cfgErr != nil {
			cancel(cfgErr)
		}
		close(configReady)
	})
	for range min(3, len(blobs)) {
		wg.Go(func() {
			for b := range jobs {
				if ctx.Err() != nil {
					return
				}
				_, err := os.Stat(b.path)
				if os.IsNotExist(err) {
					err = c.downloadLayer(ctx, b.digest, b.path)
				}
				if err != nil {
					cancel(fmt.Errorf("layer %s: %w", b.digest[:12], err))
					return
				}
				close(b.ready)
			}
		})
	}
	for i, layer := range mf.Layers {
		b := blobs[layer.Digest]
		logf("  layer %d/%d  %s  %.1fMB", i+1, len(mf.Layers), b.digest[:19], float64(layer.Size)/(1024*1024))
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-b.ready:
		}
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		if err := extractCachedLayer(b.digest, b.path, rootfs); err != nil {
			return nil, fmt.Errorf("layer %s: %w", b.digest[:12], err)
		}
	}
	<-configReady
	return cfg, cfgErr
}

// Verify the same open file we extract, even on cache hits.
func extractCachedLayer(digest, layerCacheFile, destDir string) error {
	f, err := os.Open(layerCacheFile)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return err
	}
	if "sha256:"+hex.EncodeToString(h.Sum(nil)) != digest {
		return fmt.Errorf("cached layer integrity failure: %s", digest)
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return applyLayerFile(f, destDir)
}

func (c *ociClient) downloadLayer(ctx context.Context, digest, destFile string) error {
	if err := os.MkdirAll(filepath.Dir(destFile), 0755); err != nil {
		return err
	}
	path := fmt.Sprintf("/v2/%s/blobs/%s", c.repo, digest)
	resp, err := c.getContext(ctx, path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("blob %s: HTTP %d", digest[:12], resp.StatusCode)
	}

	f, err := os.CreateTemp(filepath.Dir(destFile), ".blob-*")
	if err != nil {
		return err
	}

	tmp := f.Name()
	defer os.Remove(tmp)
	h := sha256.New()
	_, err = io.Copy(f, io.TeeReader(resp.Body, h))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}

	// Verify digest.
	got := "sha256:" + hex.EncodeToString(h.Sum(nil))
	if got != digest {
		_ = os.Remove(tmp)
		return fmt.Errorf("digest mismatch: want %s got %s", digest[:12], got[:12])
	}
	return os.Rename(tmp, destFile)
}

// applyLayer extracts a gzip-compressed tar layer into destDir, applying
// OCI whiteout rules (delete markers) and respecting symlinks.
func applyLayer(layerFile, destDir string) error {
	f, err := os.Open(layerFile)
	if err != nil {
		return err
	}
	defer f.Close()

	return applyLayerFile(f, destDir)
}
func applyLayerFile(f *os.File, destDir string) error {
	gr, err := gzip.NewReader(f)
	if err != nil {
		// Not gzipped — try raw tar.
		f.Seek(0, io.SeekStart)
		return applyTar(tar.NewReader(f), destDir)
	}
	defer gr.Close()
	return applyTar(tar.NewReader(gr), destDir)
}

func validDigest(d string) bool {
	if !strings.HasPrefix(d, "sha256:") || len(d) != 71 {
		return false
	}
	_, err := hex.DecodeString(d[7:])
	return err == nil
}

func decodeDescriptor(r io.Reader, digest string, out any) error {
	const max = 16 << 20
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return err
	}
	if len(b) > max {
		return fmt.Errorf("registry descriptor too large")
	}
	if digest != "" && fmt.Sprintf("sha256:%x", sha256.Sum256(b)) != digest {
		return fmt.Errorf("registry descriptor digest mismatch")
	}
	return json.Unmarshal(b, out)
}

// Root confines every operation, including ancestors introduced as symlinks
// by earlier entries. Never truncate existing inodes shared with other trees.
func applyTar(tr *tar.Reader, destDir string) error {
	root, err := os.OpenRoot(destDir)
	if err != nil {
		return err
	}
	defer root.Close()
	buf := make([]byte, 32*1024)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(h.Name)
		if !filepath.IsLocal(name) {
			return fmt.Errorf("nonlocal archive path %q", h.Name)
		}
		if name == "." {
			if h.Typeflag == tar.TypeDir {
				continue
			}
			return fmt.Errorf("invalid archive root")
		}
		dir, base := filepath.Dir(name), filepath.Base(name)
		if err = root.MkdirAll(dir, 0755); err != nil {
			return err
		}
		if base == ".wh..wh..opq" {
			entries, err := fs.ReadDir(root.FS(), dir)
			if err != nil {
				return err
			}
			for _, e := range entries {
				if err = root.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
					return err
				}
			}
			continue
		}
		if victim, ok := strings.CutPrefix(base, ".wh."); ok {
			if victim == "" || victim == "." || victim == ".." {
				return fmt.Errorf("invalid whiteout")
			}
			if err = root.RemoveAll(filepath.Join(dir, victim)); err != nil {
				return err
			}
			continue
		}
		mode := h.FileInfo().Mode() & (os.ModePerm | os.ModeSticky)
		if h.Typeflag == tar.TypeDir {
			if err = root.MkdirAll(name, mode.Perm()); err != nil {
				return err
			}
			if st, err := root.Lstat(name); err != nil || !st.IsDir() {
				return fmt.Errorf("invalid directory %s", name)
			}
		} else {
			if err = root.Remove(name); err != nil && !os.IsNotExist(err) {
				return err
			}
			switch h.Typeflag {
			case tar.TypeReg, tar.TypeRegA:
				f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
				if err != nil {
					return err
				}
				// Avoid allocating a new transfer buffer for every small file.
				_, writeErr := io.CopyBuffer(struct{ io.Writer }{f}, tr, buf)
				closeErr := f.Close()
				if writeErr != nil {
					return writeErr
				}
				if closeErr != nil {
					return closeErr
				}
			case tar.TypeSymlink:
				if err = root.Symlink(h.Linkname, name); err != nil {
					return err
				}
			case tar.TypeLink:
				if !filepath.IsLocal(h.Linkname) {
					return fmt.Errorf("nonlocal archive link")
				}
				st, err := root.Lstat(h.Linkname)
				if err != nil || !st.Mode().IsRegular() {
					return fmt.Errorf("invalid archive link source")
				}
				if err = root.Link(h.Linkname, name); err != nil {
					return err
				}
				continue
			case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
				continue
			default:
				return fmt.Errorf("unsupported tar type %d", h.Typeflag)
			}
		}
		if runtime.GOOS == "linux" && os.Getuid() == 0 {
			if h.Uid < 0 || h.Gid < 0 || uint64(h.Uid) >= 1<<32-1 || uint64(h.Gid) >= 1<<32-1 {
				return fmt.Errorf("invalid owner")
			}
			if err = root.Lchown(name, h.Uid, h.Gid); err != nil {
				return err
			}
		}
		if h.Typeflag != tar.TypeSymlink {
			if err = root.Chmod(name, mode); err != nil {
				return err
			}
		}
	}
}

// cmdImagePull pulls an image to the local cache.
// Usage: station image pull <image>
func cmdImagePull(image string) {
	_, _, err := PullImage(image, func(f string, a ...any) {
		fmt.Printf(f+"\n", a...)
	})
	if err != nil {
		die("pull %s: %v", image, err)
	}
}

// cmdImageList lists cached images.
func cmdImageList() {
	entries, err := os.ReadDir(ociCacheDir())
	if err != nil {
		fmt.Println("no cached images")
		return
	}
	fmt.Printf("%-35s  %s\n", "IMAGE", "ROOTFS")
	for _, e := range entries {
		if e.IsDir() && e.Name() != "layers" {
			name := strings.NewReplacer("__", ":", "_", "/").Replace(e.Name())
			if b, err := os.ReadFile(filepath.Join(ociCacheDir(), e.Name(), "reference")); err == nil {
				name = string(b)
			}
			rootfs := filepath.Join(ociCacheDir(), e.Name(), "rootfs")
			fmt.Printf("%-35s  %s\n", name, rootfs)
		}
	}
}

// cmdImageRemove deletes a cached image.
func cmdImageRemove(image string) {
	dir := ociImageCacheDir(image)
	if err := os.RemoveAll(dir); err != nil {
		die("remove: %v", err)
	}
	fmt.Printf("removed %s\n", image)
}
