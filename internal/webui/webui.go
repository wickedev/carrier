// Package webui embeds the built web SPA (web/apps/web) and serves it with
// SPA fallback routing — the "/" surface of the unified server (plan 02 Phase
// U5). API surface rule: /v1/* = machine API, /api/* = browser control plane,
// / = this package.
//
// go:embed cannot reach outside the package directory, so the build pipeline
// (scripts/build.sh) copies web/apps/web/dist into internal/webui/dist before
// `go build`. A committed placeholder dist/index.html keeps a plain `go
// build ./...` working when the SPA has not been built; the placeholder tells
// the operator to run scripts/build.sh.
package webui

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

//go:embed all:dist
var dist embed.FS

// Handler serves the embedded SPA bundle. Real files (hashed assets, the
// favicon, …) are served as-is; every other GET falls back to index.html so
// client-side routes like /projects/123 deep-link correctly. index.html is
// served with no-cache headers because its asset references change on every
// build, while the hashed assets under /assets are immutable.
func Handler() http.Handler {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		// The dist directory is embedded at compile time; its absence is a
		// build-pipeline bug, not a runtime condition.
		panic("webui: embedded dist missing: " + err.Error())
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		p := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if p == "" || p == "." {
			p = "index.html"
		}
		if fi, err := fs.Stat(sub, p); err != nil || fi.IsDir() {
			// SPA fallback: unknown paths get the app shell, which routes
			// client-side. (This also covers the app's own 404 rendering.)
			p = "index.html"
		}
		if p == "index.html" {
			w.Header().Set("Cache-Control", "no-cache")
		} else if strings.HasPrefix(p, "assets/") {
			// Vite emits content-hashed filenames under assets/.
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		http.ServeFileFS(w, r, sub, p)
	})
}
