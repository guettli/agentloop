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
		LoopDir:  t.TempDir(),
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

// TestRunLoopWithDispatcherSkipsOnRateLimit covers issue #554: when the loop's
// forge token is exhausted, runLoopWithDispatcher must short-circuit before
// touching the dispatcher (or any forge call), log one structured backoff line,
// and return nil so tickOnce stays quiet.
func TestRunLoopWithDispatcherSkipsOnRateLimit(t *testing.T) {
	repoURL := "https://github.com/example/repo"
	configDir := writeMinimalRepoConfig(t, repoURL)
	loopName := filepath.Base(configDir)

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

	err := runLoopWithDispatcher(context.Background(), configDir, t.TempDir(), factory, nil, rl, nil, nil, nil)
	if err != nil {
		t.Fatalf("runLoopWithDispatcher returned err = %v, want nil on rate-limit skip", err)
	}
	if factoryCalls != 0 {
		t.Errorf("dispatcher factory called %d times, want 0", factoryCalls)
	}
	out := buf.String()
	if !strings.Contains(out, "forge primary rate-limit active until") {
		t.Errorf("missing backoff log line; got: %q", out)
	}
	if !strings.Contains(out, loopName) {
		t.Errorf("log line missing loop name %q; got: %q", loopName, out)
	}
	if !strings.Contains(out, until.Format(time.RFC3339)) {
		t.Errorf("log line missing reset timestamp %q; got: %q", until.Format(time.RFC3339), out)
	}
	if strings.Count(out, "rate-limit active until") != 1 {
		t.Errorf("expected exactly one backoff log line, got %d: %q",
			strings.Count(out, "rate-limit active until"), out)
	}
}

// TestRunLoopWithDispatcherIgnoresSecondaryRateLimit ensures a secondary
// (anti-abuse / Retry-After) cooldown does not gate the tick — those windows
// are short and already handled per-prompt; skipping the whole tick on them
// would needlessly stall webhook responsiveness.
func TestRunLoopWithDispatcherIgnoresSecondaryRateLimit(t *testing.T) {
	repoURL := "https://github.com/example/repo"
	configDir := writeMinimalRepoConfig(t, repoURL)
	loopName := filepath.Base(configDir)

	rl := ratelimits.New()
	rl.Note(ratelimits.State{
		Loop:         loopName,
		Repo:         repoURL,
		Kind:         ratelimits.KindSecondary,
		LimitedUntil: time.Now().Add(30 * time.Second),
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

	// Without an acpx-config the call eventually fails when LoadConfig is hit,
	// but that is fine: we only need to assert the gate did *not* fire, so
	// the dispatcher factory should not be the reason it failed.
	_ = runLoopWithDispatcher(context.Background(), configDir, t.TempDir(), factory, nil, rl, nil, nil, nil)
	if strings.Contains(buf.String(), "forge primary rate-limit active until") {
		t.Errorf("secondary cooldown wrongly gated the tick; log: %q", buf.String())
	}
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

// TestListRepoSourcesPrefersConfigDB covers the v2 daemon path (issue #683):
// when opts.ConfigDB is set and non-empty its repos are the source of truth
// for the tick, and the loop-dir is not touched.
func TestListRepoSourcesPrefersConfigDB(t *testing.T) {
	dbPath := populateConfigDB(t, "alpha", "beta")

	opts := schedulerOpts{
		LoopDir:  filepath.Join(t.TempDir(), "not-populated"),
		ConfigDB: dbPath,
	}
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
			t.Errorf("DB-mode source %q left repo unset; tickOnce would re-LoadRepo from disk", s.name)
		}
	}
}

// TestListRepoSourcesFallsBackToFileLoaderWhenDBEmpty covers the safety net
// baked into the DB path: an operator mid-import who mounts an empty DB
// should not silently see zero loops. The tick keeps scanning --loop-dir
// until the DB is populated.
func TestListRepoSourcesFallsBackToFileLoaderWhenDBEmpty(t *testing.T) {
	loopDir := writeTwoLoopFixture(t)
	dbPath := filepath.Join(t.TempDir(), "config.db")
	// Open once so the file exists and migrations run, but leave zero rows.
	store, err := configdb.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = store.Close()

	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)

	opts := schedulerOpts{LoopDir: loopDir, ConfigDB: dbPath}
	sources, err := listRepoSources(context.Background(), opts)
	if err != nil {
		t.Fatalf("listRepoSources: %v", err)
	}
	names := sourceNames(sources)
	if len(names) != 2 || names[0] != "alpha" || names[1] != "beta" {
		t.Fatalf("fallback names = %v, want [alpha beta]", names)
	}
	for _, s := range sources {
		if s.repo != nil {
			t.Errorf("file-mode source %q pre-loaded repo; tickOnce should LoadRepo per configDir", s.name)
		}
	}
	if !strings.Contains(buf.String(), "config-db") || !strings.Contains(buf.String(), "falling back") {
		t.Errorf("empty-DB fallback should log a diagnostic; got: %q", buf.String())
	}
}

// TestListRepoSourcesFileLoader is the classic v1 path: no --config-db set,
// so the tick reads its repo set from loop-dir/*/config.yaml.
func TestListRepoSourcesFileLoader(t *testing.T) {
	loopDir := writeTwoLoopFixture(t)
	sources, err := listRepoSources(context.Background(), schedulerOpts{LoopDir: loopDir})
	if err != nil {
		t.Fatalf("listRepoSources: %v", err)
	}
	names := sourceNames(sources)
	if len(names) != 2 || names[0] != "alpha" || names[1] != "beta" {
		t.Fatalf("names = %v, want [alpha beta]", names)
	}
}

// TestRunLoopFromSourceMatchesFileLoaderRateLimitSkip is the acceptance test
// called out in issue #683: a DB-populated tick and a file-populated tick take
// the same rate-limit skip path with no behaviour delta. Both variants share
// the same body via runLoopForRepo, so this pins the equivalence at the
// entrypoint tickOnce dispatches to.
func TestRunLoopFromSourceMatchesFileLoaderRateLimitSkip(t *testing.T) {
	repoURL := "https://github.com/example/repo"
	configDir := writeMinimalRepoConfig(t, repoURL)
	loopName := filepath.Base(configDir)

	dbPath := filepath.Join(t.TempDir(), "config.db")
	store, err := configdb.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	repo, err := config.LoadRepo(configDir)
	if err != nil {
		t.Fatalf("LoadRepo: %v", err)
	}
	if err := store.UpsertRepo(context.Background(), repo); err != nil {
		t.Fatalf("UpsertRepo: %v", err)
	}
	_ = store.Close()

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
	err = runLoopFromSource(context.Background(), src, t.TempDir(), factory, nil, rl, nil, nil, nil)
	if err != nil {
		t.Fatalf("runLoopFromSource returned err = %v, want nil on rate-limit skip", err)
	}
	if factoryCalls != 0 {
		t.Errorf("dispatcher factory called %d times, want 0", factoryCalls)
	}
	if !strings.Contains(buf.String(), "forge primary rate-limit active until") {
		t.Errorf("missing backoff log line; got: %q", buf.String())
	}
}

// populateConfigDB imports a two-repo fixture into a fresh DB and returns the
// DB path. Reuses writeTwoLoopFixture from config_test.go so the two loaders
// agree on the fixture surface.
func populateConfigDB(t *testing.T, wantNames ...string) string {
	t.Helper()
	loopDir := writeTwoLoopFixture(t)
	dbPath := filepath.Join(t.TempDir(), "config.db")
	if err := configImport(context.Background(), &bytes.Buffer{}, loopDir, dbPath); err != nil {
		t.Fatalf("configImport: %v", err)
	}
	if len(wantNames) > 0 {
		store, err := configdb.Open(dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = store.Close() }()
		repos, err := store.LoadAll(context.Background())
		if err != nil {
			t.Fatalf("LoadAll: %v", err)
		}
		if len(repos) != len(wantNames) {
			t.Fatalf("DB has %d repos, want %d", len(repos), len(wantNames))
		}
	}
	return dbPath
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
