package loop

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
)

// devcontainerRunner builds a hermetic Runner whose devcontainer-in-git answer
// is canned via the DevcontainerInGit hook (so no clone cache or forge is
// touched) and whose clock is a mutable pointer the caller advances to step the
// throttle interval.
func devcontainerRunner(t *testing.T, toggle bool, inGit bool, gitErr error) (*Runner, *recordedNotifier, *time.Time) {
	t.Helper()
	root := t.TempDir()
	n := &recordedNotifier{}
	clk := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	r := &Runner{
		Repo: &config.Repo{Name: "acme", Config: &config.Config{
			HeadBranch:   "main",
			Devcontainer: toggle,
		}},
		IssuesDir: filepath.Join(root, "issues"),
		Notifier:  n,
		Now:       func() time.Time { return clk },
		DevcontainerInGit: func(_ context.Context) (bool, error) {
			return inGit, gitErr
		},
	}
	return r, n, &clk
}

// The file is present in git while the toggle is off: notify exactly once, and
// stay quiet on later ticks even after the throttle interval elapses.
func TestDevcontainerActivationNotifiesOnce(t *testing.T) {
	ctx := context.Background()
	r, n, clk := devcontainerRunner(t, false, true, nil)

	for i := range 3 {
		if err := r.reconcileDevcontainerActivation(ctx); err != nil {
			t.Fatalf("tick %d: %v", i, err)
		}
		*clk = clk.Add(2 * time.Hour) // step past the throttle so the lookup re-runs
	}
	calls := n.snapshot()
	if len(calls) != 1 {
		t.Fatalf("Notify call count = %d, want 1; calls=%+v", len(calls), calls)
	}
	if !strings.Contains(calls[0].title, "acme") || !strings.Contains(calls[0].body, devcontainerConfigPath) {
		t.Errorf("notification did not name the repo/file: %+v", calls[0])
	}
}

// Within the throttle interval the git-backed lookup does not re-run, so a
// second tick shortly after the first is a no-op.
func TestDevcontainerActivationThrottled(t *testing.T) {
	ctx := context.Background()
	calls := 0
	r, _, clk := devcontainerRunner(t, false, true, nil)
	r.DevcontainerInGit = func(_ context.Context) (bool, error) { calls++; return true, nil }

	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatal(err)
	}
	*clk = clk.Add(5 * time.Minute) // still inside the interval
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("git lookup ran %d times within the throttle interval, want 1", calls)
	}
}

// Toggle on: the file is already being used, so no warning fires (and no
// git-backed lookup happens at all).
func TestDevcontainerActivationSilentWhenToggleOn(t *testing.T) {
	ctx := context.Background()
	r, n, _ := devcontainerRunner(t, true, true, nil)
	looked := false
	r.DevcontainerInGit = func(_ context.Context) (bool, error) { looked = true; return true, nil }
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatal(err)
	}
	if looked {
		t.Error("git lookup should be skipped when the toggle is on")
	}
	if calls := n.snapshot(); len(calls) != 0 {
		t.Fatalf("expected no notification, got %+v", calls)
	}
}

// No devcontainer file in git: nothing to warn about.
func TestDevcontainerActivationSilentWhenAbsent(t *testing.T) {
	ctx := context.Background()
	r, n, _ := devcontainerRunner(t, false, false, nil)
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatal(err)
	}
	if calls := n.snapshot(); len(calls) != 0 {
		t.Fatalf("expected no notification, got %+v", calls)
	}
}

// A lookup failure (fetch outage, mirror lag) must never produce a false
// "activation pending" warning; the tick skips and retries next time without
// consuming the throttle interval.
func TestDevcontainerActivationSkipsOnError(t *testing.T) {
	ctx := context.Background()
	r, n, _ := devcontainerRunner(t, false, false, errors.New("git boom"))
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatalf("a transient lookup error must not fail the tick: %v", err)
	}
	if calls := n.snapshot(); len(calls) != 0 {
		t.Fatalf("expected no notification on lookup error, got %+v", calls)
	}
	// The failed check left no throttle mark, so the next tick retries and can
	// now succeed.
	r.DevcontainerInGit = func(_ context.Context) (bool, error) { return true, nil }
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatal(err)
	}
	if calls := n.snapshot(); len(calls) != 1 {
		t.Fatalf("expected one notification after the error cleared, got %+v", calls)
	}
}

// After the mismatch is announced, the file disappearing clears the mark so a
// later re-add notifies again.
func TestDevcontainerActivationReArmsAfterFileRemoved(t *testing.T) {
	ctx := context.Background()
	r, n, clk := devcontainerRunner(t, false, true, nil)
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatal(err)
	}
	// File disappears: mark is cleared.
	*clk = clk.Add(2 * time.Hour)
	r.DevcontainerInGit = func(_ context.Context) (bool, error) { return false, nil }
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatal(err)
	}
	// File comes back: notify again.
	*clk = clk.Add(2 * time.Hour)
	r.DevcontainerInGit = func(_ context.Context) (bool, error) { return true, nil }
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatal(err)
	}
	if calls := n.snapshot(); len(calls) != 2 {
		t.Fatalf("Notify call count = %d, want 2; calls=%+v", len(calls), calls)
	}
}

// Turning the toggle on after a warning clears the mark, so turning it back off
// with the file still present re-notifies.
func TestDevcontainerActivationReArmsAfterToggleCycled(t *testing.T) {
	ctx := context.Background()
	r, n, clk := devcontainerRunner(t, false, true, nil)
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatal(err)
	}
	r.Repo.Config.Devcontainer = true
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatal(err)
	}
	*clk = clk.Add(2 * time.Hour)
	r.Repo.Config.Devcontainer = false
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatal(err)
	}
	if calls := n.snapshot(); len(calls) != 2 {
		t.Fatalf("Notify call count = %d, want 2; calls=%+v", len(calls), calls)
	}
}

// devcontainerKeyDispatcher records UseDevcontainer calls.
type devcontainerKeyDispatcher struct {
	localTestDispatcher
	off  bool
	keys []string
}

func (d *devcontainerKeyDispatcher) WantsDevcontainerRef() bool { return !d.off }

func (d *devcontainerKeyDispatcher) UseDevcontainer(_ context.Context, ref agent.DevcontainerRef) {
	d.keys = append(d.keys, ref.Key)
}

// prepareDevcontainer hands the key to a devcontainer loop's dispatcher, an
// unknown key as "", and does nothing for a plain loop (#1516 A3).
func TestPrepareDevcontainer(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		toggle bool
		key    string
		err    error
		want   []string
	}{
		{"devcontainer", true, "devcontainer-tree:abc", nil, []string{"devcontainer-tree:abc"}},
		{"key error", true, "ignored", errors.New("fetch failed"), []string{""}},
		{"plain loop", false, "devcontainer-tree:abc", nil, nil},
		{"prebuilds off", true, "devcontainer-tree:abc", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, _ := devcontainerRunner(t, tc.toggle, true, nil)
			d := &devcontainerKeyDispatcher{off: tc.name == "prebuilds off"}
			r.Dispatcher = d
			computed := false
			r.DevcontainerRef = func(context.Context) (agent.DevcontainerRef, error) {
				computed = true
				return agent.DevcontainerRef{Key: tc.key, Commit: "c0ffee"}, tc.err
			}
			r.prepareDevcontainer(ctx)
			if tc.want == nil && computed {
				t.Error("the ref was computed although nobody wants it (a fetch and a forge call per tick)")
			}
			if strings.Join(d.keys, ",") != strings.Join(tc.want, ",") || len(d.keys) != len(tc.want) {
				t.Errorf("UseDevcontainer keys = %q, want %q", d.keys, tc.want)
			}
		})
	}
}

// devcontainerKeyAt keys on .devcontainer/ alone, unless devcontainer.json
// reaches outside it; no .devcontainer/ is "".
func TestDevcontainerKeyAt(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "repo")
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	git("init", "-q", "-b", "main")
	commit := func(f, content string) string {
		p := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", ".")
		git("-c", "user.email=t@example.com", "-c", "user.name=test", "commit", "-qm", f)
		return git("rev-parse", "HEAD")
	}
	none := commit("README.md", "hi\n")
	if key, err := devcontainerKeyAt(ctx, dir, none); err != nil || key != "" {
		t.Fatalf("no .devcontainer: %q, %v", key, err)
	}
	c1 := commit(".devcontainer/devcontainer.json", `{"build": {"dockerfile": "Dockerfile"}}`)
	k1, err := devcontainerKeyAt(ctx, dir, c1)
	if err != nil || !strings.HasPrefix(k1, "devcontainer-tree:") {
		t.Fatalf("key = %q, %v", k1, err)
	}
	cDots := commit(".devcontainer/devcontainer.json", `{"build": {"dockerfile": "Dockerfile"}, "postCreateCommand": "echo Installing..."}`)
	if k, _ := devcontainerKeyAt(ctx, dir, cDots); !strings.HasPrefix(k, "devcontainer-tree:") {
		t.Errorf("an ellipsis in a command is no parent path: key = %q", k)
	}
	commit(".devcontainer/devcontainer.json", `{"build": {"dockerfile": "Dockerfile"}}`)
	c2 := commit("main.go", "package main\n")
	if k2, _ := devcontainerKeyAt(ctx, dir, c2); k2 != k1 {
		t.Errorf("a commit outside .devcontainer changed the key: %s -> %s", k1, k2)
	}
	for _, cfg := range []string{
		`{"build": {"dockerfile": "Dockerfile", "context": ".."}}`,
		`{"build": {"dockerfile": "Dockerfile", "context": "./.."}}`,
		`{"build": {"dockerfile": "./../Dockerfile"}}`,
	} {
		c := commit(".devcontainer/devcontainer.json", cfg)
		if k, _ := devcontainerKeyAt(ctx, dir, c); !strings.HasPrefix(k, "repo-tree:") {
			t.Errorf("%s: key = %q, want the repo tree", cfg, k)
		}
	}
	commit(".devcontainer/devcontainer.json", `{"build": {"dockerfile": "Dockerfile"}}`)
	sub := commit(".devcontainer/py/devcontainer.json", `{"build": {"context": "../.."}}`)
	if k, _ := devcontainerKeyAt(ctx, dir, sub); !strings.HasPrefix(k, "repo-tree:") {
		t.Errorf("a sub-folder config reaching outside: key = %q, want the repo tree", k)
	}
	git("rm", "-q", ".devcontainer/py/devcontainer.json")
	git("-c", "user.email=t@example.com", "-c", "user.name=test", "commit", "-qm", "rm")
	if err := os.Symlink("../go.mod", filepath.Join(dir, ".devcontainer", "go.mod")); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("-c", "user.email=t@example.com", "-c", "user.name=test", "commit", "-qm", "symlink")
	if k, _ := devcontainerKeyAt(ctx, dir, git("rev-parse", "HEAD")); !strings.HasPrefix(k, "repo-tree:") {
		t.Errorf("a symlink in .devcontainer: key = %q, want the repo tree", k)
	}
	k3, _ := devcontainerKeyAt(ctx, dir, git("rev-parse", "HEAD"))
	c4 := commit("main.go", "package main // changed\n")
	if k4, _ := devcontainerKeyAt(ctx, dir, c4); k4 == k3 {
		t.Error("with a repo-root build context, a commit anywhere must change the key")
	}
}
