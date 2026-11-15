package api

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// WithWeb keeps API routing intact, including when the build is unavailable.
func WithWeb(next http.Handler, directory string) http.Handler {
	root, err := filepath.Abs(directory)
	if err != nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if r.Method != "GET" && r.Method != "HEAD" || strings.HasPrefix(path, "/api") || path == "/docs" || path == "/openapi.json" || path == "/healthz" || path == "/readyz" || path == "/settings" {
			next.ServeHTTP(w, r)
			return
		}
		name := strings.TrimPrefix(path, "/")
		if path == "/" || path == "/experiments" || strings.HasPrefix(path, "/experiments/") || strings.HasPrefix(path, "/attempts/") {
			name = "index.html"
		}
		for _, part := range strings.Split(name, "/") {
			if part == "" || strings.HasPrefix(part, ".") || strings.Contains(part, "\\") {
				http.NotFound(w, r)
				return
			}
		}
		resolved, e := filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(name)))
		if e != nil {
			next.ServeHTTP(w, r)
			return
		}
		rel, e := filepath.Rel(root, resolved)
		info, statErr := os.Stat(resolved)
		if e != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || statErr != nil || !info.Mode().IsRegular() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		http.ServeFile(w, r, resolved)
	})
}
