package webui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
