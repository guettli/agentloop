package webui

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestClientDownload(t *testing.T) {
	s, _ := newTestServer(t)
	dir := t.TempDir()
	s.cfg.ClientsDir = dir
	if err := os.WriteFile(filepath.Join(dir, "agentloop-darwin-arm64"), []byte("mach-o"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "agentloop-windows-amd64.exe"), []byte("pe"), 0o755); err != nil {
		t.Fatal(err)
	}
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	rec := get("/downloads/agentloop/darwin/arm64")
	if rec.Code != http.StatusOK || rec.Body.String() != "mach-o" ||
		rec.Header().Get("Content-Disposition") != `attachment; filename="agentloop"` {
		t.Errorf("darwin: %d %q %v", rec.Code, rec.Body, rec.Header())
	}
	if rec := get("/downloads/agentloop/windows/amd64"); rec.Code != http.StatusOK ||
		rec.Header().Get("Content-Disposition") != `attachment; filename="agentloop.exe"` {
		t.Errorf("windows: %d %v", rec.Code, rec.Header())
	}
	for _, p := range []string{
		"/downloads/agentloop/linux/amd64",          // not built here
		"/downloads/agentloop/plan9/amd64",          // unknown platform
		"/downloads/agentloop/darwin/..%2f..%2fetc", // traversal
	} {
		if rec := get(p); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d", p, rec.Code)
		}
	}
}

// The Dockerfile's clients stage builds exactly the platforms the route
// serves.
func TestClientPlatformsMatchDockerfile(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "docker", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`for t in ([a-z0-9/ ]+); do`).FindSubmatch(b)
	if m == nil {
		t.Fatal("no `for t in …; do` loop in the clients stage")
	}
	built := map[string]bool{}
	for _, p := range strings.Fields(string(m[1])) {
		built[p] = true
	}
	served := map[string]bool{}
	for goos, arches := range clientPlatforms {
		for arch := range arches {
			served[goos+"/"+arch] = true
		}
	}
	if fmt.Sprint(built) != fmt.Sprint(served) {
		t.Errorf("Dockerfile builds %v, the route serves %v", built, served)
	}
}
