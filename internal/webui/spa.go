package webui

import (
	"errors"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

// spaPrefix is the in-binary path the Vite output is embedded under. See
// server.go for the //go:embed directive that populates spaFS.
const spaPrefix = "frontend/dist"

// spaIndex is the single HTML entry-point the SPA fallback rewrites unknown
// routes to. The Svelte 5 + svelte-spa-router shell uses hash-based routing,
// so the same index.html drives every client-side path.
const spaIndex = "index.html"

// spaRoot returns the embedded dist directory rebased so paths look like
// "/index.html" rather than "/frontend/dist/index.html".
func spaRoot() fs.FS {
	sub, err := fs.Sub(spaFS, spaPrefix)
	if err != nil {
		// Unreachable: spaPrefix is part of the embedded path and must
		// always be a valid sub-directory of the FS.
		panic(err)
	}
	return sub
}

// handleSPA serves the embedded Vite output and falls back to index.html for
// any path that does not resolve to a real file. The fallback lets the
// client-side router own its URL space without the Go server needing to know
// the route table.
//
// Reserved server-side prefixes (the JSON API, the WebAuthn endpoints, the
// webhook receiver, /logout, /metrics) are excluded explicitly: a stale URL
// or a misconfigured scraper hitting them must get a clean 404 rather than
// the SPA shell pretending to be that endpoint.
func (s *Server) handleSPA(w http.ResponseWriter, r *http.Request) {
	if isReservedPath(r.URL.Path) {
		http.NotFound(w, r)
		return
	}
	root := spaRoot()
	name := strings.TrimPrefix(r.URL.Path, "/")
	if name == "" {
		name = spaIndex
	}
	if !serveSPAFile(w, r, root, name) {
		// Unknown path — let the client-side router decide what to do.
		_ = serveSPAFile(w, r, root, spaIndex)
	}
}

// serveSPAFile opens name from root and writes it to w. Returns false when the
// file does not exist (so the caller can fall back to index.html) and true
// once a response (success OR a non-404 error like 500) has been written.
func serveSPAFile(w http.ResponseWriter, r *http.Request, root fs.FS, name string) bool {
	f, err := root.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return true
	}
	defer func() { _ = f.Close() }()

	st, err := f.Stat()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return true
	}
	if st.IsDir() {
		// http.ServeContent does not serve directories; treat as miss so the
		// caller falls back to index.html.
		return false
	}
	rs, ok := f.(readSeeker)
	if !ok {
		http.Error(w, "embedded SPA file is not seekable", http.StatusInternalServerError)
		return true
	}
	http.ServeContent(w, r, path.Base(name), st.ModTime(), rs)
	return true
}

// readSeeker is the interface http.ServeContent needs. The embed.FS returns
// files that implement it, but spelling the constraint out keeps the type
// assertion above explicit.
type readSeeker interface {
	Read(p []byte) (int, error)
	Seek(offset int64, whence int) (int64, error)
}

// isReservedPath reports whether the URL belongs to one of the server-side
// endpoints the SPA must never shadow.
func isReservedPath(p string) bool {
	switch {
	case strings.HasPrefix(p, "/api/"):
		return true
	case strings.HasPrefix(p, "/auth/"):
		return true
	case strings.HasPrefix(p, "/webhooks/"):
		return true
	case p == "/logout":
		return true
	case p == "/metrics":
		return true
	}
	return false
}

// Compile-time guard that the SPA bundle is non-empty: the embed directive
// only verifies that the directory exists; without index.html the SPA
// fallback would 404 every request, so we surface that as a startup panic
// instead.
func init() {
	root := spaRoot()
	if _, err := fs.Stat(root, spaIndex); err != nil {
		panic("internal/webui: SPA bundle missing " + spaIndex +
			" — run `pnpm --filter agentloop-webui build` before `go build`: " + err.Error())
	}
}
