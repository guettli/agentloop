package webui

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/guettli/agentloop/internal/meta"
)

// TestPRDiffThreeDot builds a two-branch git repo, seeds a per-loop
// clone-cache from it, primes an issue's meta with a PR number and stubs the
// PRLookup callback so PRDiff can run end-to-end. Verifies the returned
// payload has the expected shape and file contents.
func TestPRDiffThreeDot(t *testing.T) {
	loopName := "demo"
	loopDir := t.TempDir()
	dataDir := t.TempDir()

	if err := os.MkdirAll(filepath.Join(loopDir, loopName, "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, loopName, "config.yaml"),
		[]byte("repoURL: https://example.com/x/y\nusernames: [alice]\ndefaultPrompts: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, loopName, "prompts", "code.md"),
		[]byte("---\ninputLabel: loop/code\ninProcessLabel: loop/code-in-process\noutputLabel: loop/code-done\n---\ncode body\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Origin: two branches (main + feature) with a clear diff.
	origin := filepath.Join(t.TempDir(), "origin")
	mustGit(t, "", "init", "-b", "main", origin)
	writeFileTest(t, origin, "README.md", "hello\n")
	mustGit(t, origin, "add", ".")
	mustGit(t, origin, "-c", "user.email=t@e.com", "-c", "user.name=t", "commit", "-m", "init")
	mustGit(t, origin, "checkout", "-b", "feature")
	writeFileTest(t, origin, "README.md", "hello\nworld\n")
	writeFileTest(t, origin, "new.txt", "brand new\n")
	mustGit(t, origin, "add", ".")
	mustGit(t, origin, "-c", "user.email=t@e.com", "-c", "user.name=t", "commit", "-m", "feat")
	mustGit(t, origin, "checkout", "main")

	// Clone-cache mirrors the daemon's `<dataDir>/<loop>/clone-cache` layout.
	cache := filepath.Join(dataDir, loopName, "clone-cache")
	mustGit(t, "", "clone", "--branch", "main", "--", origin, cache)

	// Issue meta with a code-pr-number stored — PRDiff picks it up here.
	metaDir := filepath.Join(dataDir, loopName, "issues", "42"+MetaSuffix)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := meta.New(metaDir).Set("code-pr-number", strconv.Itoa(7)); err != nil {
		t.Fatal(err)
	}

	d := NewData(storeFromDir(t, loopDir), dataDir)
	d.PRLookup = func(loop string, n int) (PRInfo, bool) {
		if loop != loopName || n != 7 {
			return PRInfo{}, false
		}
		return PRInfo{
			Number:     7,
			BaseBranch: "main",
			HeadBranch: "feature",
			HTMLURL:    "https://example.com/pr/7",
		}, true
	}

	view, err := d.PRDiff(loopName, 42)
	if err != nil {
		t.Fatalf("PRDiff: %v", err)
	}
	if view.Number != 7 || view.BaseBranch != "main" || view.HeadBranch != "feature" {
		t.Errorf("PRDiff view header wrong: %+v", view)
	}
	if view.BaseSHA == "" || view.HeadSHA == "" || view.MergeBaseSHA == "" {
		t.Errorf("expected non-empty SHAs, got %+v", view)
	}

	byPath := map[string]PRDiffFile{}
	for _, f := range view.Files {
		byPath[f.Path] = f
	}
	if len(view.Files) != 2 {
		t.Fatalf("want 2 files, got %d: %+v", len(view.Files), view.Files)
	}
	if r, ok := byPath["README.md"]; !ok || r.Status != "M" || r.NewText == "" {
		t.Errorf("README.md file wrong: %+v", r)
	}
	if n, ok := byPath["new.txt"]; !ok || n.Status != "A" || n.NewText != "brand new\n" {
		t.Errorf("new.txt file wrong: %+v", n)
	}
}

// TestPRDiffMissingPR asserts a plain fs.ErrNotExist when the issue has no
// recorded PR (nothing in per-issue meta).
func TestPRDiffMissingPR(t *testing.T) {
	loopName := "demo"
	loopDir := t.TempDir()
	dataDir := t.TempDir()

	if err := os.MkdirAll(filepath.Join(loopDir, loopName, "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, loopName, "config.yaml"),
		[]byte("repoURL: https://example.com/x/y\nusernames: [alice]\ndefaultPrompts: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, loopName, "prompts", "code.md"),
		[]byte("---\ninputLabel: loop/code\ninProcessLabel: loop/code-in-process\noutputLabel: loop/code-done\n---\ncode body\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	metaDir := filepath.Join(dataDir, loopName, "issues", "1"+MetaSuffix)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}

	d := NewData(storeFromDir(t, loopDir), dataDir)
	// Force PRLookup so we exercise the "no PR meta" branch and don't hit
	// ErrNoPRLookup.
	d.PRLookup = func(string, int) (PRInfo, bool) { return PRInfo{}, false }

	_, err := d.PRDiff(loopName, 1)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("got %v, want fs.ErrNotExist", err)
	}
}

// TestPRDiffNoLookup asserts the ErrNoPRLookup path — used when the daemon
// runs without a PR mirror (read-only `serve` command).
func TestPRDiffNoLookup(t *testing.T) {
	loopName := "demo"
	loopDir := t.TempDir()
	dataDir := t.TempDir()

	if err := os.MkdirAll(filepath.Join(loopDir, loopName, "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, loopName, "config.yaml"),
		[]byte("repoURL: https://example.com/x/y\nusernames: [alice]\ndefaultPrompts: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, loopName, "prompts", "code.md"),
		[]byte("---\ninputLabel: loop/code\ninProcessLabel: loop/code-in-process\noutputLabel: loop/code-done\n---\ncode body\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	metaDir := filepath.Join(dataDir, loopName, "issues", "1"+MetaSuffix)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := meta.New(metaDir).Set("code-pr-number", "7"); err != nil {
		t.Fatal(err)
	}

	d := NewData(storeFromDir(t, loopDir), dataDir)
	_, err := d.PRDiff(loopName, 1)
	if !errors.Is(err, ErrNoPRLookup) {
		t.Fatalf("got %v, want ErrNoPRLookup", err)
	}
}

// writeFileTest and mustGit are tiny helpers duplicated here (rather than
// pulled from testhelper_test.go) to keep the PRDiff test self-contained.
func writeFileTest(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}
