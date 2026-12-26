// ui_assets.go — serving for the embedded dashboard: long-lived caching for
// content-hashed assets, precompressed (.br/.gz) variants emitted by the
// dashboard build, and index.html for every page address so that links,
// refreshes and bookmarks work on any dashboard page.
package main

import (
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
)

var compressibleUIExt = map[string]bool{
	".js":   true,
	".css":  true,
	".html": true,
	".svg":  true,
	".json": true,
	".txt":  true,
	".xml":  true,
	".map":  true,
}

// uiAssetPrefix holds files whose name contains a hash of their content.
const uiAssetPrefix = "assets/"

func uiAssetHandler(root fs.FS) http.Handler {
	fileServer := http.FileServer(http.FS(root))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/")
		ext := path.Ext(p)

		if strings.HasPrefix(p, uiAssetPrefix) && uiFileExists(root, p) {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			// HTML and other entry points must revalidate so dashboard
			// updates take effect right after a relayd upgrade.
			w.Header().Set("Cache-Control", "no-cache")
		}

		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && compressibleUIExt[ext] {
			w.Header().Add("Vary", "Accept-Encoding")
			accept := r.Header.Get("Accept-Encoding")
			for _, cand := range []struct{ enc, suffix string }{{"br", ".br"}, {"gzip", ".gz"}} {
				if !strings.Contains(accept, cand.enc) {
					continue
				}
				compressed := p + cand.suffix
				if !uiFileExists(root, compressed) {
					continue
				}
				if ct := mime.TypeByExtension(ext); ct != "" {
					w.Header().Set("Content-Type", ct)
				}
				w.Header().Set("Content-Encoding", cand.enc)
				r2 := r.Clone(r.Context())
				r2.URL.Path = "/" + compressed
				fileServer.ServeHTTP(w, r2)
				return
			}
		}
		fileServer.ServeHTTP(w, r)
	})
}

// uiPageHandler serves files that exist and answers every other address with
// the dashboard itself, which then opens the page named in the URL. Missing
// assets stay a 404: an HTML answer to a script request hides the real error.
func uiPageHandler(root fs.FS) http.Handler {
	assets := uiAssetHandler(root)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/")
		if p != "" && (strings.HasPrefix(p, uiAssetPrefix) || uiFileExists(root, p)) {
			assets.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			httpError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Add("Vary", "Accept-Encoding")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		accept := r.Header.Get("Accept-Encoding")
		for _, cand := range []struct{ enc, suffix string }{{"br", ".br"}, {"gzip", ".gz"}, {"", ""}} {
			if !strings.Contains(accept, cand.enc) {
				continue
			}
			page, err := fs.ReadFile(root, "index.html"+cand.suffix)
			if err != nil {
				continue
			}
			if cand.enc != "" {
				w.Header().Set("Content-Encoding", cand.enc)
			}
			_, _ = w.Write(page)
			return
		}
		http.NotFound(w, r)
	})
}

func uiFileExists(root fs.FS, name string) bool {
	info, err := fs.Stat(root, name)
	return err == nil && !info.IsDir()
}

// redirectToDashboard keeps the query: GitHub check links (?deploy=) and the
// GitHub App callbacks (?github=) arrive at the server root.
func redirectToDashboard(w http.ResponseWriter, r *http.Request) {
	target := "/dashboard/"
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	http.Redirect(w, r, target, http.StatusFound)
}
