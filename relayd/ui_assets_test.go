package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestUIAssetHandlerServesPrecompressed(t *testing.T) {
	root := fstest.MapFS{
		"assets/app.js":    {Data: []byte("console.log('full source')")},
		"assets/app.js.gz": {Data: []byte("gzip-bytes")},
		"assets/app.js.br": {Data: []byte("br-bytes")},
		"index.html":       {Data: []byte("<html></html>")},
	}
	h := uiAssetHandler(root)

	req := httptest.NewRequest("GET", "/assets/app.js", nil)
	req.Header.Set("Accept-Encoding", "gzip, br")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Content-Encoding"); got != "br" {
		t.Fatalf("Content-Encoding = %q, want br", got)
	}
	if rec.Body.String() != "br-bytes" {
		t.Fatalf("expected brotli payload, got %q", rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Fatalf("hashed assets must be immutable, got %q", got)
	}
	if got := rec.Header().Get("Content-Type"); got == "" || got == "application/gzip" {
		t.Fatalf("Content-Type must reflect the original asset, got %q", got)
	}

	// gzip-only client gets the gzip variant.
	req = httptest.NewRequest("GET", "/assets/app.js", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}

	// No Accept-Encoding: identity bytes.
	req = httptest.NewRequest("GET", "/assets/app.js", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("identity response must have no Content-Encoding, got %q", got)
	}
	if rec.Body.String() != "console.log('full source')" {
		t.Fatalf("expected original payload, got %q", rec.Body.String())
	}

	// HTML revalidates instead of caching forever.
	req = httptest.NewRequest("GET", "/index.html", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("html Cache-Control = %q, want no-cache", got)
	}
}

func TestUIPageHandlerServesEveryPageAddress(t *testing.T) {
	root := fstest.MapFS{
		"index.html":    {Data: []byte("<html>page</html>")},
		"index.html.br": {Data: []byte("br-page")},
		"assets/app.js": {Data: []byte("app")},
		"icon.svg":      {Data: []byte("<svg/>")},
	}
	h := uiPageHandler(root)
	for _, tc := range []struct {
		method, path, accept string
		code                 int
		body, cache          string
	}{
		{"GET", "/", "", 200, "<html>page</html>", "no-cache"},
		{"GET", "/p/shop/deployments", "", 200, "<html>page</html>", "no-cache"},
		{"GET", "/p/release-1.2/logs", "gzip, br", 200, "br-page", "no-cache"},
		{"GET", "/assets", "", 200, "<html>page</html>", "no-cache"},
		{"GET", "/icon.svg", "", 200, "<svg/>", "no-cache"},
		{"GET", "/assets/app.js", "", 200, "app", "public, max-age=31536000, immutable"},
		{"GET", "/assets/gone.js", "", 404, "", ""},
		{"POST", "/p/shop", "", 405, "", ""},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Accept-Encoding", tc.accept)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.code {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.path, rec.Code, tc.code)
		}
		if tc.body != "" && rec.Body.String() != tc.body {
			t.Errorf("%s %s body = %q, want %q", tc.method, tc.path, rec.Body.String(), tc.body)
		}
		if tc.cache != "" && rec.Header().Get("Cache-Control") != tc.cache {
			t.Errorf("%s %s Cache-Control = %q, want %q", tc.method, tc.path, rec.Header().Get("Cache-Control"), tc.cache)
		}
		if tc.code == 404 && strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
			t.Errorf("%s: a missing asset must not be cached", tc.path)
		}
	}
}

func TestDashboardRedirectKeepsQuery(t *testing.T) {
	for in, want := range map[string]string{
		"/":                  "/dashboard/",
		"/?deploy=abc":       "/dashboard/?deploy=abc",
		"/?github=installed": "/dashboard/?github=installed",
	} {
		rec := httptest.NewRecorder()
		redirectToDashboard(rec, httptest.NewRequest("GET", in, nil))
		if got := rec.Header().Get("Location"); got != want {
			t.Errorf("%s redirects to %q, want %q", in, got, want)
		}
	}
}

// The GitHub App form posts to github.com, which form-action has to allow.
func TestControlCSPAllowsGitHubAppForm(t *testing.T) {
	w := httptest.NewRecorder()
	setControlSecurityHeaders(w, httptest.NewRequest(http.MethodGet, "/dashboard/", nil))
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self' https://github.com") {
		t.Fatal(csp)
	}
}
