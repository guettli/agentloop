package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/configdb"
)

// runConfig drives the config subtree the same way main() does. Used by the
// stub-behaviour tests below so they exercise the wired-in cobra command tree
// (flag parsing, hidden flags, arg tolerance) rather than the sentinel error
// in isolation.
func runConfig(args []string) error {
	cmd := newConfigCmd()
	cmd.SetArgs(args)
	return cmd.Execute()
}

// TestConfigImportReportsMigration pins the operator-facing message for the
// removed `config import` subcommand (issue #839). The stub tolerates the
// legacy positional argument and the removed --config-db flag so a pre-#839
// script sees the migration hint instead of a flag-parse or arity error.
func TestConfigImportReportsMigration(t *testing.T) {
	cases := [][]string{
		{"import"},
		{"import", "repo"},
		{"import", "--config-db", "/tmp/x.db", "repo"},
	}
	for _, args := range cases {
		err := runConfig(args)
		if err == nil {
			t.Fatalf("runConfig(%v) succeeded, want migration error", args)
		}
		msg := err.Error()
		for _, want := range []string{"issue #839", "Web UI", "config.yaml"} {
			if !strings.Contains(msg, want) {
				t.Errorf("runConfig(%v) error missing %q; got: %v", args, want, err)
			}
		}
	}
}

// TestConfigExportReportsMigration mirrors TestConfigImportReportsMigration
// for the `export` companion. The stub does not mention config.yaml directly
// — export used to write it — so the "no file layout to write back to"
// phrasing is what tests pin.
func TestConfigExportReportsMigration(t *testing.T) {
	cases := [][]string{
		{"export"},
		{"export", "out"},
		{"export", "--config-db", "/tmp/x.db", "out"},
	}
	for _, args := range cases {
		err := runConfig(args)
		if err == nil {
			t.Fatalf("runConfig(%v) succeeded, want migration error", args)
		}
		msg := err.Error()
		for _, want := range []string{"issue #839", "config.yaml"} {
			if !strings.Contains(msg, want) {
				t.Errorf("runConfig(%v) error missing %q; got: %v", args, want, err)
			}
		}
	}
}

// TestConfigListShow drives the list/show paths against a store populated
// directly via configdb.UpsertRepo so a future refactor of printRepo cannot
// silently drop a field the operator depends on to spot-check the DB.
func TestConfigListShow(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "config.db")
	upsertMinimalRepos(t, dbPath, "alpha", "beta")

	var listBuf bytes.Buffer
	if err := configList(context.Background(), &listBuf, dbPath); err != nil {
		t.Fatalf("configList: %v", err)
	}
	if !strings.Contains(listBuf.String(), "alpha") || !strings.Contains(listBuf.String(), "beta") {
		t.Errorf("list should surface both repo names, got:\n%s", listBuf.String())
	}
	var showBuf bytes.Buffer
	if err := configShow(context.Background(), &showBuf, dbPath, "alpha"); err != nil {
		t.Fatalf("configShow: %v", err)
	}
	s := showBuf.String()
	for _, want := range []string{"Repo:", "alpha", "RepoURL:", "Prompts"} {
		if !strings.Contains(s, want) {
			t.Errorf("show output missing %q; got:\n%s", want, s)
		}
	}
}

// TestConfigShowMissing pins the "no such repo" error path so an operator
// running `config show typo` sees a clear message, not a generic DB error.
func TestConfigShowMissing(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "config.db")
	// Open once so migrations run and the file exists.
	s, err := configdb.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = s.Close()

	err = configShow(context.Background(), &bytes.Buffer{}, dbPath, "nope")
	if err == nil {
		t.Fatal("expected error when repo is missing")
	}
	if !strings.Contains(err.Error(), "no repo") {
		t.Errorf("error should mention the missing repo, got: %v", err)
	}
}

// upsertMinimalRepos writes one minimal Repo per name straight into the DB at
// dbPath via configdb.UpsertRepo, then closes the store so the caller can
// re-open it. Each repo carries a single "plan" prompt (front-matter labels
// only, no body) — enough to satisfy Repo.Validate without touching disk.
func upsertMinimalRepos(t *testing.T, dbPath string, names ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("mkdir parent of %s: %v", dbPath, err)
	}
	store, err := configdb.Open(dbPath)
	if err != nil {
		t.Fatalf("open %s: %v", dbPath, err)
	}
	defer func() { _ = store.Close() }()
	for _, name := range names {
		repo := minimalRepo(name)
		if err := store.UpsertRepo(context.Background(), repo); err != nil {
			t.Fatalf("UpsertRepo %q: %v", name, err)
		}
	}
}

// minimalRepo returns the smallest *config.Repo that satisfies Repo.Validate:
// a Config with the required repoURL/usernames plus one prompt whose labels
// are unique within the repo. Used by tests that only need "some repo exists
// in the DB" and do not care about its exact shape.
func minimalRepo(name string) *config.Repo {
	cfg := &config.Config{
		RepoURL:   "https://github.com/guettli/" + name,
		Usernames: []string{"guettli"},
	}
	cfg.ApplyDefaults()
	// applyDefaults skips fields with a non-zero baseline, so pin the two
	// rate-limit / windowed defaults tests observe by hand — otherwise
	// Config.Validate would reject the zero values.
	if cfg.RateLimitWindow == 0 {
		cfg.RateLimitWindow = config.DefaultRateLimitWindow
	}
	if cfg.RateLimitMax == 0 {
		cfg.RateLimitMax = config.DefaultRateLimitMax
	}
	if cfg.IdleAlertWindow == 0 {
		cfg.IdleAlertWindow = config.DefaultIdleAlertWindow
	}
	if cfg.StuckAlertWindow == 0 {
		cfg.StuckAlertWindow = config.DefaultStuckAlertWindow
	}
	prompt := &config.Prompt{
		Name:                        "plan",
		Path:                        "<test>/plan.md",
		InputLabel:                  "loop/" + name + "-plan",
		InProcessLabel:              "loop/" + name + "-plan" + config.InProcessSuffix,
		OutputLabel:                 "loop/" + name + "-plan" + config.DoneSuffix,
		OpenOnly:                    true,
		Concurrency:                 config.DefaultConcurrency,
		Timeout:                     config.DefaultTimeout,
		MaxRestarts:                 config.DefaultMaxRestarts,
		MaxInfraRetries:             config.DefaultMaxInfraRetries,
		MaxTimeouts:                 config.DefaultMaxTimeouts,
		MaxCIFixes:                  config.DefaultMaxCIFixes,
		MaxIssueUpdates:             config.DefaultMaxIssueUpdates,
		MaxPRFeedback:               config.DefaultMaxPRFeedback,
		MergeMethod:                 config.DefaultMergeMethod,
		MaxConflictFixes:            config.DefaultMaxConflictFixes,
		MergeFixConcurrency:         config.DefaultMergeFixConcurrency,
		MaxUnknownMergeabilityPolls: config.DefaultMaxUnknownMergeabilityPolls,
		Body:                        "body for " + name,
	}
	return &config.Repo{
		Name:           name,
		Config:         cfg,
		Prompts:        []*config.Prompt{prompt},
		Builtin:        map[string]bool{},
		AcpxConfigYAML: "agent: claude\nglobalArgs: [--approve-all]\n",
	}
}

// TestResolveConfigDBPathXDG covers the fallback default outside a Pod: the
// path is derived from $XDG_CONFIG_HOME, matching the convention in
// internal/auth. Inside a Pod the /data/config.db path is asserted implicitly
// by the constant — no need to fake KUBERNETES_SERVICE_HOST in tests.
func TestResolveConfigDBPathXDG(t *testing.T) {
	if _, had := os.LookupEnv("KUBERNETES_SERVICE_HOST"); had {
		t.Setenv("KUBERNETES_SERVICE_HOST", "")
		_ = os.Unsetenv("KUBERNETES_SERVICE_HOST")
	}
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	got, err := resolveConfigDBPath("")
	if err != nil {
		t.Fatalf("resolveConfigDBPath: %v", err)
	}
	want := filepath.Join(xdg, "agentloop", "config.db")
	if got != want {
		t.Errorf("path = %q, want %q", got, want)
	}
	// An explicit value wins over the default.
	got, err = resolveConfigDBPath("/tmp/explicit.db")
	if err != nil {
		t.Fatalf("resolveConfigDBPath explicit: %v", err)
	}
	if got != "/tmp/explicit.db" {
		t.Errorf("explicit path = %q, want /tmp/explicit.db", got)
	}
}
