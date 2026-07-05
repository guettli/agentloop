package clone

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// initTwoBranch creates a non-bare git repo with a main branch and a feature
// branch, each carrying a distinct change so DiffFiles has something to say.
// The returned path is usable as an "origin" for git fetch tests.
//
// main:      README.md + old.txt
// feature:   README.md (modified) + new.txt (added), old.txt (removed)
func initTwoBranch(t *testing.T) (dir string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "origin")
	mustGit(t, "", "init", "-b", "main", dir)
	writeFile(t, dir, "README.md", "hello\nworld\n")
	writeFile(t, dir, "old.txt", "goodbye\n")
	mustGit(t, dir, "add", ".")
	mustGit(t, dir, "-c", "user.email=t@example.com", "-c", "user.name=test", "commit", "-m", "init")

	mustGit(t, dir, "checkout", "-b", "feature")
	writeFile(t, dir, "README.md", "hello\nrevised\nworld\n")
	writeFile(t, dir, "new.txt", "brand new\n")
	mustGit(t, dir, "rm", "old.txt")
	mustGit(t, dir, "add", ".")
	mustGit(t, dir, "-c", "user.email=t@example.com", "-c", "user.name=test", "commit", "-m", "feature")

	mustGit(t, dir, "checkout", "main")
	return dir
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func TestDiffFilesAddModifyDelete(t *testing.T) {
	origin := initTwoBranch(t)
	ctx := context.Background()

	baseSHA, err := ResolveRef(ctx, origin, "main")
	if err != nil {
		t.Fatalf("resolve main: %v", err)
	}
	headSHA, err := ResolveRef(ctx, origin, "feature")
	if err != nil {
		t.Fatalf("resolve feature: %v", err)
	}
	mb, err := MergeBase(ctx, origin, baseSHA, headSHA)
	if err != nil {
		t.Fatalf("merge-base: %v", err)
	}
	// The two branches share the initial commit, so the merge base is
	// baseSHA itself.
	if mb != baseSHA {
		t.Fatalf("merge-base = %q, want %q", mb, baseSHA)
	}

	changes, err := DiffFiles(ctx, origin, baseSHA, headSHA)
	if err != nil {
		t.Fatalf("DiffFiles: %v", err)
	}

	byPath := map[string]FileChange{}
	for _, c := range changes {
		byPath[c.Path] = c
	}

	if got, want := len(changes), 3; got != want {
		t.Fatalf("changes = %d, want %d: %+v", got, want, changes)
	}

	if c, ok := byPath["README.md"]; !ok {
		t.Fatalf("no change for README.md")
	} else if c.Status != "M" || c.Additions != 1 || c.Deletions != 0 {
		t.Errorf("README.md: got %+v", c)
	}

	if c, ok := byPath["new.txt"]; !ok {
		t.Fatalf("no change for new.txt")
	} else if c.Status != "A" || c.Additions != 1 {
		t.Errorf("new.txt: got %+v", c)
	}

	if c, ok := byPath["old.txt"]; !ok {
		t.Fatalf("no change for old.txt")
	} else if c.Status != "D" || c.Deletions != 1 {
		t.Errorf("old.txt: got %+v", c)
	}
}

func TestFileContentAt(t *testing.T) {
	origin := initTwoBranch(t)
	ctx := context.Background()

	// Existing file at head.
	content, tooLarge, err := FileContentAt(ctx, origin, "feature", "README.md")
	if err != nil {
		t.Fatalf("FileContentAt README@feature: %v", err)
	}
	if tooLarge {
		t.Fatalf("README should not be too large")
	}
	if !strings.Contains(string(content), "revised") {
		t.Fatalf("feature README missing 'revised': %q", content)
	}

	// Deleted file: not present on feature — empty return, no error.
	content, tooLarge, err = FileContentAt(ctx, origin, "feature", "old.txt")
	if err != nil {
		t.Fatalf("FileContentAt deleted: %v", err)
	}
	if len(content) != 0 || tooLarge {
		t.Fatalf("deleted file should return empty content, got %q tooLarge=%v", content, tooLarge)
	}

	// Added file: not present on main.
	content, _, err = FileContentAt(ctx, origin, "main", "new.txt")
	if err != nil {
		t.Fatalf("FileContentAt added-on-base: %v", err)
	}
	if len(content) != 0 {
		t.Fatalf("added file on base side should be empty, got %q", content)
	}
}

func TestDiffFilesRename(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "origin")
	mustGit(t, "", "init", "-b", "main", dir)
	writeFile(t, dir, "one.txt", "hello world\nsecond line\n")
	mustGit(t, dir, "add", ".")
	mustGit(t, dir, "-c", "user.email=t@example.com", "-c", "user.name=test", "commit", "-m", "init")

	mustGit(t, dir, "checkout", "-b", "feature")
	mustGit(t, dir, "mv", "one.txt", "two.txt")
	mustGit(t, dir, "-c", "user.email=t@example.com", "-c", "user.name=test", "commit", "-m", "rename")

	ctx := context.Background()
	baseSHA, _ := ResolveRef(ctx, dir, "main")
	headSHA, _ := ResolveRef(ctx, dir, "feature")

	changes, err := DiffFiles(ctx, dir, baseSHA, headSHA)
	if err != nil {
		t.Fatalf("DiffFiles: %v", err)
	}
	if len(changes) != 1 {
		t.Fatalf("changes = %+v, want 1", changes)
	}
	c := changes[0]
	if c.Status != "R" || c.OldPath != "one.txt" || c.Path != "two.txt" {
		t.Errorf("got %+v", c)
	}
}

func TestDiffFilesBinary(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "origin")
	mustGit(t, "", "init", "-b", "main", dir)
	// A file with a NUL byte is treated as binary by git.
	if err := os.WriteFile(filepath.Join(dir, "b.bin"), []byte{0, 1, 2, 3, 4, 5}, 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, dir, "add", ".")
	mustGit(t, dir, "-c", "user.email=t@example.com", "-c", "user.name=test", "commit", "-m", "init")

	mustGit(t, dir, "checkout", "-b", "feature")
	if err := os.WriteFile(filepath.Join(dir, "b.bin"), []byte{0, 6, 7, 8, 9}, 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, dir, "add", ".")
	mustGit(t, dir, "-c", "user.email=t@example.com", "-c", "user.name=test", "commit", "-m", "change bin")

	ctx := context.Background()
	baseSHA, _ := ResolveRef(ctx, dir, "main")
	headSHA, _ := ResolveRef(ctx, dir, "feature")

	changes, err := DiffFiles(ctx, dir, baseSHA, headSHA)
	if err != nil {
		t.Fatalf("DiffFiles: %v", err)
	}
	if len(changes) != 1 {
		t.Fatalf("changes = %+v, want 1", changes)
	}
	c := changes[0]
	if !c.Binary || c.Path != "b.bin" {
		t.Errorf("got %+v; want Binary=true, Path=b.bin", c)
	}
}

func TestFetchRefs(t *testing.T) {
	origin := initTwoBranch(t)
	cache := filepath.Join(t.TempDir(), "cache")
	ctx := context.Background()

	// Prime the cache pointing at main. Ensure uses --branch so only main is
	// tracked; a fresh FetchRefs must add origin/feature.
	if err := Ensure(ctx, origin, "main", cache, ""); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if err := FetchRefs(ctx, cache, "", "feature", "main"); err != nil {
		t.Fatalf("FetchRefs: %v", err)
	}
	if _, err := ResolveRef(ctx, cache, "origin/feature"); err != nil {
		t.Fatalf("origin/feature not resolvable after FetchRefs: %v", err)
	}
}
