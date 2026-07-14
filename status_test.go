package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/meta"
)

// runStatus drives the status command the way main() does, without
// constructing the full root command tree.
func runStatus(args []string) error {
	cmd := newStatusCmd()
	cmd.SetArgs(args)
	return cmd.Execute()
}

// fixedNow is the wall clock used by the status tests so "started X ago"
// numbers are deterministic.
var fixedNow = time.Date(2026, 5, 31, 12, 0, 0, 0, time.UTC)

func now() time.Time { return fixedNow }

// liveSelf is a lock.Info whose owner is this test process — Live() will
// return true because the current process exists and its argv contains the
// test binary path.
func liveSelf(t *testing.T) lock.Info {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return lock.Info{PID: os.Getpid(), Match: filepath.Base(exe)}
}

// seedConfigDB returns a config DB path prepopulated with the named repos.
// Used by status_test to exercise printStatus without needing a real repo/
// tree on disk.
func seedConfigDB(t *testing.T, names ...string) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "config.db")
	store, err := configdb.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()
	for _, name := range names {
		repo := &config.Repo{
			Name: name,
			Dir:  "/tmp/" + name,
			Config: &config.Config{
				RepoURL:          "https://example.com/x/" + name,
				Usernames:        []string{"tester"},
				HeadBranch:       config.DefaultHeadBranch,
				RateLimitWindow:  config.DefaultRateLimitWindow,
				RateLimitMax:     config.DefaultRateLimitMax,
				DefaultPrompts:   false,
				IdleAlertWindow:  config.DefaultIdleAlertWindow,
				StuckAlertWindow: config.DefaultStuckAlertWindow,
			},
			Prompts: []*config.Prompt{
				statusValidPrompt("plan"),
			},
			Builtin: map[string]bool{},
		}
		if err := store.UpsertRepo(context.Background(), repo); err != nil {
			t.Fatalf("UpsertRepo %s: %v", name, err)
		}
	}
	return dbPath
}

func statusValidPrompt(name string) *config.Prompt {
	base := "loop/" + name
	return &config.Prompt{
		Name:                        name,
		Path:                        "/tmp/" + name + ".md",
		InputLabel:                  base,
		InProcessLabel:              base + config.InProcessSuffix,
		OutputLabel:                 base + config.DoneSuffix,
		OpenOnly:                    true,
		Concurrency:                 config.DefaultConcurrency,
		Timeout:                     config.DefaultTimeout,
		MaxRestarts:                 config.DefaultMaxRestarts,
		MaxInfraRetries:             config.DefaultMaxInfraRetries,
		MaxTimeouts:                 config.DefaultMaxTimeouts,
		MaxCIFixes:                  config.DefaultMaxCIFixes,
		CIPendingTimeout:            config.DefaultCIPendingTimeout,
		MaxIssueUpdates:             config.DefaultMaxIssueUpdates,
		MaxPRFeedback:               config.DefaultMaxPRFeedback,
		MergeMethod:                 config.DefaultMergeMethod,
		MaxConflictFixes:            config.DefaultMaxConflictFixes,
		MergeFixConcurrency:         config.DefaultMergeFixConcurrency,
		MaxUnknownMergeabilityPolls: config.DefaultMaxUnknownMergeabilityPolls,
		Body:                        "body for " + name,
	}
}

func TestPrintStatusNoRepos(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "config.db")
	// Open once so migrations run and the file exists, but leave zero rows.
	s, err := configdb.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = s.Close()

	dataDir := t.TempDir()
	var buf bytes.Buffer
	if err := printStatus(context.Background(), &buf, dbPath, dataDir, now()); err != nil {
		t.Fatalf("printStatus: %v", err)
	}
	if !strings.Contains(buf.String(), "no repos in config-db") {
		t.Fatalf("expected 'no repos in config-db' in output:\n%s", buf.String())
	}
}

func TestPrintStatusEmptyRepo(t *testing.T) {
	dbPath := seedConfigDB(t, "demo")
	dataDir := t.TempDir()

	var buf bytes.Buffer
	if err := printStatus(context.Background(), &buf, dbPath, dataDir, now()); err != nil {
		t.Fatalf("printStatus: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"Global lock: free", "Repo: demo", "(no runtime data yet)"} {
		if !strings.Contains(out, want) {
			t.Errorf("expected %q in output:\n%s", want, out)
		}
	}
}

// TestPrintStatusLiveLockAndRun is the happy-path case: an issue with a live
// per-issue lock, a recorded prompt, two run dirs (so the rate-limit count is
// > 0) and a parseable successful result.
func TestPrintStatusLiveLockAndRun(t *testing.T) {
	dbPath := seedConfigDB(t, "demo")
	dataDir := t.TempDir()

	metaDir := filepath.Join(dataDir, "demo", "issues", "42.meta")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	info := liveSelf(t)
	if err := lock.Write(filepath.Join(metaDir, "agent.lock"), info); err != nil {
		t.Fatal(err)
	}
	store := meta.New(metaDir)
	if err := store.Set("prompt", "plan"); err != nil {
		t.Fatal(err)
	}
	// Two runs: one in the current rate-limit window, one older (so the count
	// is 1, not 2). LatestRunDir picks the newer one.
	if _, err := store.CreateRun(now().Add(-30 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateRun(now().Add(-2 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	latest, ok, err := store.LatestRunDir()
	if err != nil || !ok {
		t.Fatalf("LatestRunDir: ok=%v err=%v", ok, err)
	}
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"All done"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
	if err := os.WriteFile(filepath.Join(latest, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := printStatus(context.Background(), &buf, dbPath, dataDir, now()); err != nil {
		t.Fatalf("printStatus: %v", err)
	}
	got := buf.String()
	wants := []string{
		"Repo: demo",
		"Issue #42",
		fmt.Sprintf("Lock: live (PID %d", info.PID),
		"Prompt: plan",
		"Latest run: run-",
		"started 30m0s ago",
		"Result: success",
		`stopReason="end_turn"`,
		"Rate limit: 1/10 in last hour",
	}
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("expected %q in output:\n%s", w, got)
		}
	}
}

// TestPrintStatusStaleLockAndMissingOutput covers the "stuck agent" case the
// status command is meant to surface: the lockfile names a long-dead PID and
// the run produced no parseable output yet.
func TestPrintStatusStaleLockAndMissingOutput(t *testing.T) {
	dbPath := seedConfigDB(t, "demo")
	dataDir := t.TempDir()

	metaDir := filepath.Join(dataDir, "demo", "issues", "7.meta")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// PID well outside the live range; Live() will return false.
	if err := lock.Write(filepath.Join(metaDir, "agent.lock"),
		lock.Info{PID: 4000000, Match: "nonexistent"}); err != nil {
		t.Fatal(err)
	}
	if _, err := meta.New(metaDir).CreateRun(now().Add(-5 * time.Minute)); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := printStatus(context.Background(), &buf, dbPath, dataDir, now()); err != nil {
		t.Fatalf("printStatus: %v", err)
	}
	got := buf.String()
	for _, w := range []string{
		"Issue #7",
		"Lock: stale (PID 4000000",
		"Result: not available",
	} {
		if !strings.Contains(got, w) {
			t.Errorf("expected %q in output:\n%s", w, got)
		}
	}
}

func TestPrintStatusReportsGlobalLock(t *testing.T) {
	dbPath := seedConfigDB(t, "demo")
	dataDir := t.TempDir()

	info := liveSelf(t)
	if err := lock.Write(filepath.Join(dataDir, globalLockFile), info); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := printStatus(context.Background(), &buf, dbPath, dataDir, now()); err != nil {
		t.Fatalf("printStatus: %v", err)
	}
	if !strings.Contains(buf.String(), "Global lock: live") {
		t.Fatalf("expected live global lock in output:\n%s", buf.String())
	}
}

// TestPrintStatusReportsCooldown surfaces the repo-wide Anthropic-quota wait
// finishOne writes (issue #126). When the file is present and in the future,
// it must show up in the repo's section so operators can see why a repo is
// quiet.
func TestPrintStatusReportsCooldown(t *testing.T) {
	dbPath := seedConfigDB(t, "demo")
	dataDir := t.TempDir()

	cooldownPath := filepath.Join(dataDir, "demo", "cooldown.json")
	if err := os.MkdirAll(filepath.Dir(cooldownPath), 0o755); err != nil {
		t.Fatal(err)
	}
	until := now().Add(2 * time.Hour)
	cd := fmt.Sprintf(`{"until":%q}`, until.UTC().Format(time.RFC3339Nano))
	if err := os.WriteFile(cooldownPath, []byte(cd), 0o644); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := printStatus(context.Background(), &buf, dbPath, dataDir, now()); err != nil {
		t.Fatalf("printStatus: %v", err)
	}
	got := buf.String()
	if !strings.Contains(got, "Cooldown: rate-limited until") {
		t.Errorf("expected cooldown line in output:\n%s", got)
	}
	if !strings.Contains(got, "in 2h0m0s") {
		t.Errorf("expected remaining-time hint in output:\n%s", got)
	}
}

// TestPrintStatusReportsExpiredCooldown: a stale cooldown file (whose reset
// time has already passed) is reported as "expired" so an operator can tell
// "still pausing" from "the next tick will resume".
func TestPrintStatusReportsExpiredCooldown(t *testing.T) {
	dbPath := seedConfigDB(t, "demo")
	dataDir := t.TempDir()

	cooldownPath := filepath.Join(dataDir, "demo", "cooldown.json")
	if err := os.MkdirAll(filepath.Dir(cooldownPath), 0o755); err != nil {
		t.Fatal(err)
	}
	past := now().Add(-30 * time.Minute)
	cd := fmt.Sprintf(`{"until":%q}`, past.UTC().Format(time.RFC3339Nano))
	if err := os.WriteFile(cooldownPath, []byte(cd), 0o644); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := printStatus(context.Background(), &buf, dbPath, dataDir, now()); err != nil {
		t.Fatalf("printStatus: %v", err)
	}
	if !strings.Contains(buf.String(), "Cooldown: expired") {
		t.Fatalf("expected expired-cooldown line:\n%s", buf.String())
	}
}

func TestMetaDirNumber(t *testing.T) {
	cases := map[string]struct {
		n  int
		ok bool
	}{
		"42.meta":  {42, true},
		"0.meta":   {0, true},
		"42":       {0, false},
		"x.meta":   {0, false},
		"4.meta.x": {0, false},
	}
	for in, want := range cases {
		n, ok := metaDirNumber(in)
		if n != want.n || ok != want.ok {
			t.Errorf("metaDirNumber(%q) = (%d, %v), want (%d, %v)", in, n, ok, want.n, want.ok)
		}
	}
}

func TestRunStatusRejectsArgs(t *testing.T) {
	if err := runStatus([]string{"unexpected-positional"}); err == nil {
		t.Fatal("runStatus with positional args should error")
	}
}
