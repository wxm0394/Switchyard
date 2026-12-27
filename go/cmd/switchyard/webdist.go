package main

// The admin panel is embedded into the binary so a single downloaded
// file is the whole product. Release builds copy the Vite output into
// dist/ before `go build` (see .github/workflows/release.yml and the
// Dockerfile); the committed dist/index.html is only a placeholder so
// plain `go build`/`go test` work without a frontend build. An
// explicit SWITCHYARD_STATIC_DIR (or a dist/ next to the binary)
// still takes precedence for development and existing deployments.

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

//go:embed all:dist
var embeddedDist embed.FS

func embeddedSPAHandler() (http.Handler, bool) {
	sub, err := fs.Sub(embeddedDist, "dist")
	if err != nil {
		return nil, false
	}
	if _, err := fs.Stat(sub, "index.html"); err != nil {
		return nil, false
	}
	fileServer := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/v1/") {
			http.NotFound(w, r)
			return
		}
		rel := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if rel != "" && rel != "." {
			if info, err := fs.Stat(sub, rel); err == nil && !info.IsDir() {
				fileServer.ServeHTTP(w, r)
				return
			}
		}
		r.URL.Path = "/"
		fileServer.ServeHTTP(w, r)
	}), true
}
