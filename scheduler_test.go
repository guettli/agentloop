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

// writeMinimalRepoConfig creates a repo config directory that LoadRepo accepts:
// a config.yaml with the required fields plus one prompt file.
func writeMinimalRepoConfig(t *testing.T, repoURL string) string {
	t.Helper()
	dir := t.TempDir()
	cfg := "repoURL: " + repoURL + "\nusernames: [tester]\ndefaultPrompts: false\n"
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	promptsDir := filepath.Join(dir, "prompts")
	if err := os.MkdirAll(promptsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	prompt := "---\n" +
		"inputLabel: loop/plan\n" +
		"inProcessLabel: loop/plan" + config.InProcessSuffix + "\n" +
		"outputLabel: loop/plan" + config.DoneSuffix + "\n" +
		"---\nplan\n"
	if err := os.WriteFile(filepath.Join(promptsDir, "plan.md"), []byte(prompt), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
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
	configDir := writeMinimalRepoConfig(t, repoURL)
	loopName := filepath.Base(configDir)

	repo, err := config.LoadRepo(configDir)
	if err != nil {
		t.Fatalf("LoadRepo: %v", err)
	}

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
	if err := runLoopFromSource(context.Background(), src, t.TempDir(), factory, nil, rl, nil, nil, nil); err != nil {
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

// TestRunLoopFromSourceRejectsEmptyAcpxConfig pins the v2 invariant (issue
// #687): with the loop/ tree gone, the acpx-config must live in the DB. A
// repo whose row has an empty acpx_config column is a config error, not a
// silent no-op.
func TestRunLoopFromSourceRejectsEmptyAcpxConfig(t *testing.T) {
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

	factory := func(*config.Repo) (agent.Dispatcher, error) {
		return nil, nil
	}
	src := repoSource{name: repo.Name, repo: repo}
	err := runLoopFromSource(context.Background(), src, t.TempDir(), factory, nil, nil, nil, nil, nil)
	if err == nil {
		t.Fatal("expected an error when acpx-config is missing from the DB, got nil")
	}
	if !strings.Contains(err.Error(), "acpx-config") {
		t.Errorf("error should mention acpx-config, got: %v", err)
	}
}

// populateConfigDB imports a two-repo fixture into a fresh DB and returns the
// opened store. Reuses writeTwoLoopFixture from config_test.go.
func populateConfigDB(t *testing.T, wantNames ...string) *configdb.Store {
	t.Helper()
	loopDir := writeTwoLoopFixture(t)
	dbPath := filepath.Join(t.TempDir(), "config.db")
	if err := configImport(context.Background(), &bytes.Buffer{}, loopDir, dbPath); err != nil {
		t.Fatalf("configImport: %v", err)
	}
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
