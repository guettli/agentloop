package spa

import (
	"io/fs"
	"testing"
)

// TestEmbedHasBundle asserts the committed Vite build is present and embedded —
// the same guarantee the CI build-check enforces, but at `go test` time so a
// stale/empty dist fails fast.
func TestEmbedHasBundle(t *testing.T) {
	if !HasIndex() {
		t.Fatal("no index.html embedded; run `task build:spa` and commit internal/webui/spa/dist")
	}
	root := FS()
	if _, err := fs.Stat(root, "index.html"); err != nil {
		t.Fatalf("index.html not at FS root: %v", err)
	}
	entries, err := fs.ReadDir(root, "assets")
	if err != nil {
		t.Fatalf("read assets dir: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("assets directory is empty")
	}
}
