// Package spa embeds the built Web UI single-page app (issue #448) and exposes
// it as an fs.FS. The bundle is produced by `task build:spa` (Vite) into the
// dist/ subdirectory.
//
// The bundle is a build artifact and is NOT committed — its content-hashed
// filenames churned every PR diff. It is built in CI (.dagger withSPA), in the
// Docker image (docker/Dockerfile spa stage) and on demand locally. Only
// dist/README.md is tracked, which keeps `//go:embed all:dist` compilable when
// no bundle has been built (and documents the setup in place); such a binary
// compiles and runs but serves no UI (HasIndex reports false and the daemon
// logs a warning). Run `task build:spa` before `go build` / `go run` to get a
// working UI.
//
// The daemon mounts this from internal/webui.Server.routes whenever a bundle
// is embedded; the original AGENTLOOP_SPA=on soak gate was removed in #477.
package spa

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var embedded embed.FS

// FS returns the built SPA rooted at the dist directory (so "index.html" and
// "assets/..." are top-level). It panics only if the embed is malformed, which
// is a build-time guarantee, not a runtime condition.
func FS() fs.FS {
	sub, err := fs.Sub(embedded, "dist")
	if err != nil {
		panic("webui/spa: " + err.Error())
	}
	return sub
}

// HasIndex reports whether a real bundle is embedded (index.html present and
// non-empty). A placeholder/empty dist returns false so the daemon can log a
// clear warning instead of serving a blank page.
func HasIndex() bool {
	b, err := fs.ReadFile(embedded, "dist/index.html")
	return err == nil && len(b) > 0
}
