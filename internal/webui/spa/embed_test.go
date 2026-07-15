package spa

import (
	"io/fs"
	"testing"
)

// TestEmbedHasBundle asserts that when a Vite build is embedded it is
// well-formed (index.html at the FS root, a non-empty assets dir). The bundle
// is a build artifact, not committed (see embed.go), so a checkout that has not
// run `task build:spa` embeds only the tracked README.md placeholder — this
// skips there rather than failing. CI builds the SPA before `go test` (.dagger
// withSPA), so the assertions still run in the pipeline.
func TestEmbedHasBundle(t *testing.T) {
	if !HasIndex() {
		t.Skip("no bundle embedded; run `task build:spa` to build the Web UI (CI builds it before testing)")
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
