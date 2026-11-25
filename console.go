package main

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

//go:embed all:console/dist
var consoleDist embed.FS

func serveConsole(w http.ResponseWriter, r *http.Request) {
	dist, err := fs.Sub(consoleDist, "console/dist")
	if err != nil {
		http.Error(w, "console unavailable", http.StatusInternalServerError)
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/")
	p = strings.TrimPrefix(p, "console/")
	p = strings.TrimPrefix(p, "console")
	if p == "" {
		p = "index.html"
	}
	// SPA fallback for console routes, but serve real files when present.
	clean := path.Clean("/" + p)
	clean = strings.TrimPrefix(clean, "/")
	if clean == "." || clean == "" {
		clean = "index.html"
	}
	serveFile := func(name string, cache string) {
		b, err := fs.ReadFile(dist, name)
		if err != nil { http.NotFound(w, r); return }
		w.Header().Set("Cache-Control", cache)
		ctype := "application/octet-stream"
		switch path.Ext(name) {
		case ".html": ctype = "text/html; charset=utf-8"
		case ".js": ctype = "application/javascript; charset=utf-8"
		case ".css": ctype = "text/css; charset=utf-8"
		case ".svg": ctype = "image/svg+xml"
		case ".json": ctype = "application/json; charset=utf-8"
		case ".png": ctype = "image/png"
		case ".ico": ctype = "image/x-icon"
		}
		w.Header().Set("Content-Type", ctype)
		_, _ = w.Write(b)
	}
	if f, err := dist.Open(clean); err == nil {
		f.Close()
		cache := "no-store"
		if strings.HasPrefix(clean, "assets/") { cache = "public, max-age=31536000, immutable" }
		serveFile(clean, cache)
		return
	}
	// Fallback to index.html for SPA paths.
	serveFile("index.html", "no-store")
}
