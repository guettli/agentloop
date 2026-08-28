package main

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/k8s"
	"github.com/guettli/agentloop/internal/loop"
	"github.com/guettli/agentloop/internal/ratelimits"
)

// TestRunSchedulerOutsideClusterFailsFast asserts that with
// KUBERNETES_SERVICE_HOST unset, runScheduler returns the explicit
// "must run inside a Kubernetes Pod" error rather than silently falling
// back to a local tick loop.
func TestRunSchedulerOutsideClusterFailsFast(t *testing.T) {
	if _, had := os.LookupEnv("KUBERNETES_SERVICE_HOST"); had {
		t.Setenv("KUBERNETES_SERVICE_HOST", "")
		_ = os.Unsetenv("KUBERNETES_SERVICE_HOST")
	}
	if k8s.InCluster() {
		t.Skip("test only meaningful when not running inside a real cluster")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err := runScheduler(ctx, schedulerOpts{
		DataDir:  t.TempDir(),
		Interval: 50 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("runScheduler must error outside Kubernetes, got nil")
	}
	if !strings.Contains(err.Error(), "KUBERNETES_SERVICE_HOST") {
		t.Fatalf("error should mention KUBERNETES_SERVICE_HOST, got %v", err)
	}
}

// minimalRepoWithURL returns a valid *config.Repo whose repoURL is the passed
// value. Used by tests that need a Repo whose forge URL matches a specific
// fixture but do not care about the rest of the shape — the rest is filled in
// via minimalRepo.
func minimalRepoWithURL(name, repoURL string) *config.Repo {
	r := minimalRepo(name)
	r.Config.RepoURL = repoURL
	return r
}

// TestSchedulerDispatcherFactoryRejectsRelativeWorkerBinary covers issue #603:
// a bare-name (or relative-path) --worker-binary would be resolved through
// $PATH by both the worker's argv[0] exec and the per-clone credential.helper.
// That is the exact fragility we are eliminating — the flag validator must
// refuse it at startup with a specific error rather than let the worker Pod
// abort mid-tick.
func TestSchedulerDispatcherFactoryRejectsRelativeWorkerBinary(t *testing.T) {
	for _, bin := range []string{"agentloop", "./agentloop", "bin/agentloop"} {
		_, err := schedulerDispatcherFactory(context.Background(), nil, schedulerOpts{
			WorkerBinary: bin,
		})
		if err == nil {
			t.Errorf("schedulerDispatcherFactory(--worker-binary=%q) succeeded, want error", bin)
			continue
		}
		if !strings.Contains(err.Error(), "must be an absolute path") {
			t.Errorf("--worker-binary=%q error = %v, want mention of %q", bin, err, "must be an absolute path")
		}
	}
}

// TestListRepoSourcesFromConfigDB covers the v2 tick source (issue #687): the
// tick reads its repo set from opts.ConfigDB, with each source's *config.Repo
// pre-populated so runLoopFromSource does not need to re-load from disk.
func TestListRepoSourcesFromConfigDB(t *testing.T) {
	store := populateConfigDB(t, "alpha", "beta")

	opts := schedulerOpts{ConfigDB: store}
	sources, err := listRepoSources(context.Background(), opts)
	if err != nil {
		t.Fatalf("listRepoSources: %v", err)
	}
	names := sourceNames(sources)
	if len(names) != 2 || names[0] != "alpha" || names[1] != "beta" {
		t.Fatalf("names = %v, want [alpha beta]", names)
	}
	for _, s := range sources {
		if s.repo == nil {
			t.Errorf("DB-mode source %q left repo unset", s.name)
		}
	}
}

// TestListRepoSourcesRequiresConfigDB pins the "the file loader is gone"
// contract from issue #687: a nil ConfigDB is a hard error, not a silent
// zero-repo tick.
func TestListRepoSourcesRequiresConfigDB(t *testing.T) {
	_, err := listRepoSources(context.Background(), schedulerOpts{})
	if err == nil {
		t.Fatal("expected error when ConfigDB is nil, got nil")
	}
	if !strings.Contains(err.Error(), "--config-db is required") {
		t.Errorf("error should call out --config-db, got: %v", err)
	}
}

// TestListRepoSourcesEmptyDBIsQuiet covers the "empty DB" edge case: no repos
// means no work, but it must not be an error — the periodic tick keeps trying
// until the operator imports something.
func TestListRepoSourcesEmptyDBIsQuiet(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "config.db")
	store, err := configdb.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)

	sources, err := listRepoSources(context.Background(), schedulerOpts{ConfigDB: store})
	if err != nil {
		t.Fatalf("listRepoSources: %v", err)
	}
	if len(sources) != 0 {
		t.Errorf("expected empty sources, got %d", len(sources))
	}
	if !strings.Contains(buf.String(), "has no repos") {
		t.Errorf("expected a 'has no repos' diagnostic, got: %q", buf.String())
	}
}

// TestRunLoopFromSourceSkipsOnRateLimit covers issue #554 in the v2 world:
// when the loop's forge token is exhausted, runLoopFromSource short-circuits
// before touching the dispatcher, logs one structured backoff line, and
// returns nil.
func TestRunLoopFromSourceSkipsOnRateLimit(t *testing.T) {
	repoURL := "https://github.com/example/repo"
	loopName := "example-loop"
	repo := minimalRepoWithURL(loopName, repoURL)

	rl := ratelimits.New()
	until := time.Now().Add(15 * time.Minute)
	rl.Note(ratelimits.State{
		Loop:         loopName,
		Repo:         repoURL,
		Kind:         ratelimits.KindPrimary,
		LimitedUntil: until,
	})

	factoryCalls := 0
	factory := func(*config.Repo) (agent.Dispatcher, error) {
		factoryCalls++
		return nil, nil
	}

	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)

	src := repoSource{name: repo.Name, repo: repo}
	if err := runLoopFromSource(context.Background(), src, t.TempDir(), "", factory, nil, rl, nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("runLoopFromSource returned err = %v, want nil on rate-limit skip", err)
	}
	if factoryCalls != 0 {
		t.Errorf("dispatcher factory called %d times, want 0", factoryCalls)
	}
	out := buf.String()
	if !strings.Contains(out, "forge primary rate-limit active; skipping tick") {
		t.Errorf("missing backoff log line; got: %q", out)
	}
	if !strings.Contains(out, loopName) {
		t.Errorf("log line missing loop name %q; got: %q", loopName, out)
	}
	if !strings.Contains(out, until.Format(time.RFC3339)) {
		t.Errorf("log line missing reset timestamp %q; got: %q", until.Format(time.RFC3339), out)
	}
}

// TestRunLoopFromSourceSkipsEmptyAcpxConfig pins the v2 invariant (issue #687):
// with the loop/ tree gone, the acpx-config must live in the DB. A repo whose
// row has an empty acpx_config column is a config error — but a persistent one,
// so runLoopForRepo logs it once and skips (returns nil) rather than re-spamming
// an identical ERROR (and failing the aggregate daemon tick) every tick forever
// (issue #969). A second tick for the same unchanged repo must not re-log.
func TestRunLoopFromSourceSkipsEmptyAcpxConfig(t *testing.T) {
	repo := &config.Repo{
		Name: "no-acpx",
		Config: &config.Config{
			RepoURL:          "https://github.com/example/repo",
			Usernames:        []string{"tester"},
			HeadBranch:       config.DefaultHeadBranch,
			RateLimitWindow:  config.DefaultRateLimitWindow,
			RateLimitMax:     config.DefaultRateLimitMax,
			DefaultPrompts:   false,
			IdleAlertWindow:  config.DefaultIdleAlertWindow,
			StuckAlertWindow: config.DefaultStuckAlertWindow,
		},
		Prompts: []*config.Prompt{},
	}

	// Reset the process-global dedup state so this test observes the first-log
	// path deterministically regardless of test ordering.
	configErrMu.Lock()
	delete(configErrLogged, repo.Name)
	configErrMu.Unlock()

	factoryCalls := 0
	factory := func(*config.Repo) (agent.Dispatcher, error) {
		factoryCalls++
		return nil, nil
	}

	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)

	src := repoSource{name: repo.Name, repo: repo}
	if err := runLoopFromSource(context.Background(), src, t.TempDir(), "", factory, nil, nil, nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("runLoopFromSource returned err = %v, want nil on missing acpx-config", err)
	}
	if factoryCalls != 0 {
		t.Errorf("dispatcher factory called %d times, want 0 (tick should be skipped)", factoryCalls)
	}
	if !strings.Contains(buf.String(), "acpx-config") {
		t.Errorf("log should mention acpx-config, got: %q", buf.String())
	}

	// A second tick for the same unchanged repo must not re-log the identical
	// error — that is the whole point of the per-process dedup.
	buf.Reset()
	if err := runLoopFromSource(context.Background(), src, t.TempDir(), "", factory, nil, nil, nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("second runLoopFromSource returned err = %v, want nil", err)
	}
	if strings.Contains(buf.String(), "acpx-config") {
		t.Errorf("second tick should not re-log the config error, got: %q", buf.String())
	}
}

// populateConfigDB builds a fresh DB, upserts one minimal repo per name via
// configdb.UpsertRepo, and returns an opened store. Reuses minimalRepo from
// config_test.go so both files agree on what "a plausible minimal Repo"
// looks like.
func populateConfigDB(t *testing.T, wantNames ...string) *configdb.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "config.db")
	upsertMinimalRepos(t, dbPath, wantNames...)
	store, err := configdb.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if len(wantNames) > 0 {
		repos, err := store.LoadAll(context.Background())
		if err != nil {
			t.Fatalf("LoadAll: %v", err)
		}
		if len(repos) != len(wantNames) {
			t.Fatalf("DB has %d repos, want %d", len(repos), len(wantNames))
		}
	}
	return store
}

func sourceNames(sources []repoSource) []string {
	names := make([]string, 0, len(sources))
	for _, s := range sources {
		names = append(names, s.name)
	}
	sort.Strings(names)
	return names
}

// TestRefuseLegacyRepoTree pins the issue #839 startup guard: a repo/ tree
// with at least one config.yaml file next to the config DB is a hard error,
// naming the offending path so the operator can act.
func TestRefuseLegacyRepoTree(t *testing.T) {
	root := t.TempDir()
	repoDir := filepath.Join(root, "repo", "demo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "config.yaml"), []byte("stray\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(root, "config.db")
	err := refuseLegacyRepoTree(dbPath)
	if err == nil {
		t.Fatal("expected refuseLegacyRepoTree to error when a repo/ tree exists")
	}
	msg := err.Error()
	for _, want := range []string{"issue #839", filepath.Join(root, "repo"), "Web UI"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error missing %q; got: %v", want, err)
		}
	}
}

// TestRefuseLegacyRepoTreeIgnoresEmptyTree covers the "operator left an empty
// repo/ directory behind but no config.yaml inside" case: nothing to warn
// about, so we let startup proceed rather than block on directory cleanup.
func TestRefuseLegacyRepoTreeIgnoresEmptyTree(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "repo", "demo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := refuseLegacyRepoTree(filepath.Join(root, "config.db")); err != nil {
		t.Errorf("empty repo/ tree should not error, got: %v", err)
	}
}

// TestPodIdentityFallsBackToHostname covers the helper used when the downward
// API has not wired POD_NAME (e.g. a misconfigured manifest). The hostname
// branch is hit on any Linux host.
func TestPodIdentityFallsBackToHostname(t *testing.T) {
	t.Setenv("POD_NAME", "")
	id := podIdentity()
	if id == "" {
		t.Fatal("podIdentity() returned empty string")
	}
	t.Setenv("POD_NAME", "leader-7")
	if got := podIdentity(); got != "leader-7" {
		t.Fatalf("podIdentity() = %q, want leader-7", got)
	}
}

// applyHints is the seam between the daemon's wake hints and the Runner. It
// carries the decision that narrows a tick, so it is worth pinning directly —
// a broken mapping here disables the feature while every layer's own tests
// still pass (issue #1224).
func TestApplyHintsNarrowsOnlyOnAPushHint(t *testing.T) {
	tests := []struct {
		name   string
		hints  *loopHints
		opened *loopHints
		want   bool
	}{
		{"no hints at all", nil, nil, false},
		{"push hint", &loopHints{RepoTriggerOnly: true}, nil, true},
		{"issue hint", &loopHints{Issues: map[int]bool{4: true}}, nil, false},
		{
			// The two hint sets are drained non-atomically, so this really can
			// happen; the ack must not be consumed by a narrowed tick.
			name:   "push hint racing an opened-issue ack",
			hints:  &loopHints{RepoTriggerOnly: true},
			opened: &loopHints{Issues: map[int]bool{7: true}},
			want:   false,
		},
		{
			name:   "push hint with an empty opened set",
			hints:  &loopHints{RepoTriggerOnly: true},
			opened: &loopHints{Issues: map[int]bool{}},
			want:   true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := &loop.Runner{}
			applyHints(r, tc.hints, tc.opened)
			if r.RepoTriggerOnly != tc.want {
				t.Errorf("RepoTriggerOnly = %v, want %v", r.RepoTriggerOnly, tc.want)
			}
		})
	}
}

func TestApplyHintsCopiesPrioritySets(t *testing.T) {
	r := &loop.Runner{}
	applyHints(r,
		&loopHints{Issues: map[int]bool{1: true}, PRs: map[int]bool{2: true}},
		&loopHints{Issues: map[int]bool{3: true}})
	if !r.PriorityIssues[1] || !r.PriorityPRs[2] || !r.OpenedIssues[3] {
		t.Errorf("hint sets not copied: issues=%v prs=%v opened=%v",
			r.PriorityIssues, r.PriorityPRs, r.OpenedIssues)
	}
}

// TestSiblingRefs verifies the wrong-repo routing candidate set is built from
// the configured repos only: the current repo is excluded, every OTHER
// configured repo is included with its parsed owner/repo, and a repo whose URL
// does not parse is skipped rather than aborting the tick (issue #1047).
func TestSiblingRefs(t *testing.T) {
	mk := func(name, url string) repoSource {
		return repoSource{name: name, repo: &config.Repo{Name: name, Config: &config.Config{RepoURL: url}}}
	}
	sources := []repoSource{
		mk("source", "https://github.com/o/source"),
		mk("target", "https://github.com/o/target"),
		mk("docs", "https://github.com/other/docs"),
		mk("broken", "::not a url::"),
	}
	got := siblingRefs(sources, "source")

	byName := map[string]loop.RepoRef{}
	for _, s := range got {
		byName[s.Name] = s
	}
	if _, ok := byName["source"]; ok {
		t.Error("the current repo must be excluded from its own candidate set")
	}
	if _, ok := byName["broken"]; ok {
		t.Error("a repo with an unparseable URL must be skipped")
	}
	tgt, ok := byName["target"]
	if !ok {
		t.Fatalf("target sibling missing; got %v", got)
	}
	if tgt.Owner != "o" || tgt.Repo != "target" || tgt.Domain != "github.com" {
		t.Errorf("target ref = %+v, want github.com o/target", tgt)
	}
	if _, ok := byName["docs"]; !ok {
		t.Error("a different-owner sibling is still a candidate (owner is checked at move time)")
	}
}
