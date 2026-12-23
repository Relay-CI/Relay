package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testBlob(data []byte) *ociDescriptor {
	return &ociDescriptor{Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(data)), Size: int64(len(data))}
}

func TestPullLayersParallelOrdered(t *testing.T) {
	t.Setenv("STATION_STATE_DIR", t.TempDir())
	layer := func(value string) []byte {
		var b bytes.Buffer
		w := tar.NewWriter(&b)
		if err := w.WriteHeader(&tar.Header{Name: "file", Mode: 0644, Size: int64(len(value))}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(value)); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	a, b, cfg := layer("first"), layer("second"), []byte("{}")
	first, second := testBlob(a), testBlob(b)
	mf := &ociManifest{Config: testBlob(cfg), Layers: []*ociDescriptor{first, second, first}}
	later := make(chan struct{})
	var one, two atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case mf.Config.Digest:
			w.Write(cfg)
		case first.Digest:
			one.Add(1)
			select {
			case <-later:
				w.Write(a)
			case <-r.Context().Done():
			}
		case second.Digest:
			w.Write(b)
			if two.Add(1) == 1 {
				close(later)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	client := ociClient{registry: strings.TrimPrefix(srv.URL, "https://"), repo: "test", http: srv.Client()}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	out := t.TempDir()
	if _, err := client.pullLayers(ctx, mf, out, t.Logf); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "file"))
	if err != nil || string(data) != "first" || one.Load() != 1 || two.Load() != 1 {
		t.Fatalf("order or deduplication failure %s %v (%d,%d)", data, err, one.Load(), two.Load())
	}
	if err := os.WriteFile(filepath.Join(ociCacheDir(), "layers", first.Digest[7:]), b, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := client.pullLayers(ctx, mf, t.TempDir(), t.Logf); err == nil || !strings.Contains(err.Error(), "integrity") {
		t.Fatalf("corrupt cache: %v", err)
	}
}

func TestPullLayersCancelsOutstandingDownload(t *testing.T) {
	t.Setenv("STATION_STATE_DIR", t.TempDir())
	cfg := []byte("{}")
	first, bad := testBlob([]byte("slow")), testBlob([]byte("bad"))
	mf := &ociManifest{Config: testBlob(cfg), Layers: []*ociDescriptor{first, bad}}
	started := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case mf.Config.Digest:
			w.Write(cfg)
		case first.Digest:
			close(started)
			<-r.Context().Done()
		case bad.Digest:
			select {
			case <-started:
				w.Write([]byte("corrupted"))
			case <-r.Context().Done():
			}
		}
	}))
	defer srv.Close()
	client := ociClient{registry: strings.TrimPrefix(srv.URL, "https://"), repo: "test", http: srv.Client()}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := client.pullLayers(ctx, mf, t.TempDir(), t.Logf); err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("expected prompt digest failure: %v", err)
	}
	if files, _ := os.ReadDir(filepath.Join(ociCacheDir(), "layers")); len(files) != 0 {
		t.Fatalf("leftovers: %v", files)
	}
}
