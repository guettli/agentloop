package clone

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestListTree(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "repo")
	mustGit(t, "", "init", "-b", "main", dir)
	for _, f := range []string{"dns/zone.txt", "dns/sub/a.txt", "src/main.go"} {
		p := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(f+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustGit(t, dir, "add", ".")
	mustGit(t, dir, "-c", "user.email=t@example.com", "-c", "user.name=test", "commit", "-m", "init")

	entries, err := ListTree(ctx, dir, "HEAD")
	if err != nil {
		t.Fatalf("ListTree: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("got %d entries: %+v", len(entries), entries)
	}
	byPath := map[string]TreeEntry{}
	for _, e := range entries {
		byPath[e.Path] = e
		if e.BlobSHA == "" || len(e.BlobSHA) < 7 {
			t.Errorf("entry %q has bad sha %q", e.Path, e.BlobSHA)
		}
	}
	if _, ok := byPath["dns/sub/a.txt"]; !ok {
		t.Errorf("nested file missing: %+v", byPath)
	}

	// Editing a file changes only its blob SHA.
	if err := os.WriteFile(filepath.Join(dir, "dns/zone.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, dir, "add", ".")
	mustGit(t, dir, "-c", "user.email=t@example.com", "-c", "user.name=test", "commit", "-m", "edit")
	after, err := ListTree(ctx, dir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	var newSHA string
	for _, e := range after {
		if e.Path == "dns/zone.txt" {
			newSHA = e.BlobSHA
		}
	}
	if newSHA == byPath["dns/zone.txt"].BlobSHA {
		t.Error("edited file kept the same blob SHA")
	}
}

func TestPathExistsAtRef(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "repo")
	mustGit(t, "", "init", "-b", "main", dir)
	for _, f := range []string{".devcontainer/devcontainer.json", "src/main.go"} {
		p := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(f+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustGit(t, dir, "add", ".")
	mustGit(t, dir, "-c", "user.email=t@example.com", "-c", "user.name=test", "commit", "-m", "init")

	present, err := PathExistsAtRef(ctx, dir, "HEAD", ".devcontainer/devcontainer.json")
	if err != nil {
		t.Fatalf("PathExistsAtRef(present): %v", err)
	}
	if !present {
		t.Error("expected .devcontainer/devcontainer.json to be reported present")
	}

	absent, err := PathExistsAtRef(ctx, dir, "HEAD", ".devcontainer/nope.json")
	if err != nil {
		t.Fatalf("PathExistsAtRef(absent): %v", err)
	}
	if absent {
		t.Error("expected a missing path to be reported absent")
	}

	// An unresolvable ref is a hard error, never a false "absent".
	if _, err := PathExistsAtRef(ctx, dir, "deadbeef", ".devcontainer/devcontainer.json"); err == nil {
		t.Error("expected an error for an unresolvable ref")
	}
	if _, err := PathExistsAtRef(ctx, dir, "", "x"); err == nil {
		t.Error("expected an error for an empty sha")
	}
	if _, err := PathExistsAtRef(ctx, dir, "HEAD", ""); err == nil {
		t.Error("expected an error for an empty path")
	}
}

func TestTreeAt(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "repo")
	mustGit(t, "", "init", "-b", "main", dir)
	write := func(f, content string) {
		p := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, dir, "add", ".")
		mustGit(t, dir, "-c", "user.email=t@example.com", "-c", "user.name=test", "commit", "-qm", f)
	}
	write(".devcontainer/devcontainer.json", "{}\n")
	first, err := TreeAt(ctx, dir, "HEAD", ".devcontainer")
	if err != nil || len(first) != 40 {
		t.Fatalf("TreeAt = %q, %v", first, err)
	}
	root1, err := TreeAt(ctx, dir, "HEAD", "")
	if err != nil || len(root1) != 40 || root1 == first {
		t.Fatalf("root TreeAt = %q, %v", root1, err)
	}

	write("src/main.go", "package main\n")
	if got, _ := TreeAt(ctx, dir, "HEAD", ".devcontainer"); got != first {
		t.Errorf("a change outside .devcontainer changed its tree: %s -> %s", first, got)
	}
	if got, _ := TreeAt(ctx, dir, "HEAD", ""); got == root1 {
		t.Error("the root tree did not change with a new file")
	}
	write(".devcontainer/Dockerfile", "FROM alpine\n")
	if got, _ := TreeAt(ctx, dir, "HEAD", ".devcontainer"); got == first {
		t.Error("a change inside .devcontainer kept its tree")
	}

	if got, err := TreeAt(ctx, dir, "HEAD", "nope"); err != nil || got != "" {
		t.Errorf("missing dir: %q, %v; want \"\", nil", got, err)
	}
	if got, err := TreeAt(ctx, dir, "HEAD", "src/main.go"); err != nil || got != "" {
		t.Errorf("a file is not a tree: %q, %v", got, err)
	}
	if _, err := TreeAt(ctx, dir, "deadbeef", ".devcontainer"); err == nil {
		t.Error("expected an error for an unresolvable ref")
	}
}
