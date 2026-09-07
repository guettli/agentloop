package retro

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/configdb"
)

// minimalPrompt returns a Prompt with the smallest field set that satisfies
// config.Repo.validate. Duplicated from status_test.statusValidPrompt (kept
// verbatim rather than exported so the two tests can evolve independently).
func minimalPrompt(name string) *config.Prompt {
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
		Body:                        "body",
	}
}

// runFixture describes a synthetic run to seed under a loop's issues/ tree.
// end derives EndTime; success flips run-stats.Success. When output is
// non-empty it is written verbatim into output.json so the aggregator has
// something to parse. When startFailure is non-nil it is written into
// start-failure.json instead.
type runFixture struct {
	loopName    string
	issue       int
	start       time.Time
	end         time.Time
	success     bool
	inputTok    int
	outputTok   int
	contextUsed int
	costUSD     float64
	model       string
	errorKind   string
	output      string
	startFail   *startFailureOnDisk
}

// seedStore returns a config-db store with the named repos, empty of prompts.
// The retro walker only reads loop names off the store, so a minimal repo row
// is enough.
func seedStore(t *testing.T, names ...string) *configdb.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "config.db")
	store, err := configdb.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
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
			Prompts: []*config.Prompt{minimalPrompt(name + "-plan")},
			Builtin: map[string]bool{},
		}
		if err := store.UpsertRepo(context.Background(), repo); err != nil {
			t.Fatalf("UpsertRepo %s: %v", name, err)
		}
	}
	return store
}

// writeRun materialises one runFixture on disk under dataDir. Mirrors the
// runtime layout: dataDir/<loop>/issues/<n>.meta/run-<ts>Z/ with run-stats.json
// and optional output.json / start-failure.json siblings.
func writeRun(t *testing.T, dataDir string, r runFixture) {
	t.Helper()
	metaDir := filepath.Join(dataDir, r.loopName, "issues", strconv.Itoa(r.issue)+metaSuffix)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runName := runPrefix + r.start.UTC().Format(runTimeLayout) + "Z"
	runDir := filepath.Join(metaDir, runName)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stats := runStatsOnDisk{
		EndTime:      r.end,
		InputTokens:  r.inputTok,
		OutputTokens: r.outputTok,
		ContextUsed:  r.contextUsed,
		CostUSD:      r.costUSD,
		Model:        r.model,
		ErrorKind:    r.errorKind,
		Success:      r.success,
	}
	body, err := json.Marshal(stats)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, runStatsFile), body, 0o644); err != nil {
		t.Fatal(err)
	}
	if r.output != "" {
		if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(r.output), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if r.startFail != nil {
		sfBody, err := json.Marshal(r.startFail)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(runDir, startFailureFile), sfBody, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestBuildAggregates covers the happy path: two loops, mixed
// success/failure runs, one run out of window, one zero-token in-flight run.
// Asserts totals, per-issue rollup, top-N retried and expensive lists, and
// the failure-class tally.
func TestBuildAggregates(t *testing.T) {
	dataDir := t.TempDir()
	store := seedStore(t, "alpha", "beta")
	now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)

	writeRun(t, dataDir, runFixture{
		loopName: "alpha", issue: 1,
		start:    now.Add(-2 * time.Hour),
		end:      now.Add(-1*time.Hour - 30*time.Minute),
		success:  true,
		inputTok: 1000, outputTok: 200, contextUsed: 40_000, costUSD: 0.05,
	})
	writeRun(t, dataDir, runFixture{
		loopName: "alpha", issue: 1,
		start:    now.Add(-1 * time.Hour),
		end:      now.Add(-45 * time.Minute),
		success:  false,
		inputTok: 500, outputTok: 50, contextUsed: 30_000,
		output: `{"jsonrpc":"2.0","id":"1","error":{"message":"You've hit your limit","data":{"errorKind":"rate_limit"}}}` + "\n",
	})
	writeRun(t, dataDir, runFixture{
		loopName: "alpha", issue: 2,
		start:    now.Add(-30 * time.Minute),
		end:      now.Add(-25 * time.Minute),
		success:  true,
		inputTok: 100_000, outputTok: 5_000, contextUsed: 120_000, costUSD: 1.25,
	})
	writeRun(t, dataDir, runFixture{
		loopName: "beta", issue: 7,
		start:    now.Add(-2 * time.Hour),
		end:      now.Add(-1 * time.Hour),
		success:  false,
		inputTok: 200, outputTok: 20,
		startFail: &startFailureOnDisk{
			EndTime: now.Add(-1 * time.Hour),
			Reason:  "DeadlineExceeded",
			Message: "worker Pod hit activeDeadlineSeconds",
			Kind:    "timeout",
			Timeout: true,
		},
	})
	writeRun(t, dataDir, runFixture{
		loopName: "beta", issue: 7,
		start:    now.Add(-45 * time.Minute),
		end:      now.Add(-40 * time.Minute),
		success:  false,
		inputTok: 300, outputTok: 40,
		startFail: &startFailureOnDisk{
			EndTime: now.Add(-40 * time.Minute),
			Reason:  "ImagePullBackOff",
			Message: "back-off pulling image",
			Kind:    "infra",
		},
	})
	// Out-of-window run: EndTime is a week ago, must be excluded.
	writeRun(t, dataDir, runFixture{
		loopName: "beta", issue: 9,
		start:    now.Add(-8 * 24 * time.Hour),
		end:      now.Add(-8 * 24 * time.Hour).Add(5 * time.Minute),
		success:  true,
		inputTok: 999_999, outputTok: 999_999,
	})
	// In-flight (zero EndTime) — must be excluded.
	writeRun(t, dataDir, runFixture{
		loopName: "beta", issue: 10,
		start:   now.Add(-15 * time.Minute),
		end:     time.Time{},
		success: false,
	})

	opts := Options{Since: now.Add(-3 * 24 * time.Hour), Until: now}
	rep, err := Build(context.Background(), store, dataDir, opts)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if rep.TotalRuns != 5 {
		t.Errorf("TotalRuns = %d, want 5", rep.TotalRuns)
	}
	if rep.Successes != 2 || rep.Failures != 3 {
		t.Errorf("success/failure = (%d, %d), want (2, 3)", rep.Successes, rep.Failures)
	}
	if rep.TotalInputTokens != 1_000+500+100_000+200+300 {
		t.Errorf("TotalInputTokens = %d, want 102000", rep.TotalInputTokens)
	}
	if rep.PeakContextUsed != 120_000 {
		t.Errorf("PeakContextUsed = %d, want 120000", rep.PeakContextUsed)
	}
	// Recorded costs sum only the two successful runs' CostUSD.
	if rep.TotalCostUSD < 1.29 || rep.TotalCostUSD > 1.31 {
		t.Errorf("TotalCostUSD = %f, want ~1.30", rep.TotalCostUSD)
	}
	// Estimated cost also includes the flat-rate estimate for zero-cost runs.
	if rep.EstimatedCostUSD <= rep.TotalCostUSD {
		t.Errorf("EstimatedCostUSD (%f) should exceed TotalCostUSD (%f)", rep.EstimatedCostUSD, rep.TotalCostUSD)
	}

	// Two issues retried twice each; the failure-heavier one leads because
	// the tiebreaker on Runs prefers more failures.
	if len(rep.TopRetried) != 2 {
		t.Fatalf("TopRetried len = %d, want 2: %+v", len(rep.TopRetried), rep.TopRetried)
	}
	if rep.TopRetried[0].Loop != "beta" || rep.TopRetried[0].Number != 7 {
		t.Errorf("TopRetried[0] = %+v, want beta#7 (higher Failures on tie)", rep.TopRetried[0])
	}
	if rep.TopRetried[1].Loop != "alpha" || rep.TopRetried[1].Number != 1 {
		t.Errorf("TopRetried[1] = %+v, want alpha#1", rep.TopRetried[1])
	}

	// The single expensive successful run is alpha#2.
	if len(rep.TopExpensive) == 0 || rep.TopExpensive[0].IssueNumber != 2 {
		t.Errorf("TopExpensive[0] = %+v, want alpha#2", rep.TopExpensive[0])
	}

	// Failure classes: one rate_limit + one timeout + one infra.
	gotClasses := map[string]int{}
	for _, fc := range rep.FailureClasses {
		gotClasses[fc.Class] = fc.Count
	}
	if gotClasses[FailureClassRateLimit] != 1 {
		t.Errorf("rate_limit count = %d, want 1", gotClasses[FailureClassRateLimit])
	}
	if gotClasses[FailureClassTimeout] != 1 {
		t.Errorf("timeout count = %d, want 1", gotClasses[FailureClassTimeout])
	}
	if gotClasses[FailureClassInfra] != 1 {
		t.Errorf("infra count = %d, want 1", gotClasses[FailureClassInfra])
	}

	// FailedRuns carries the extracted error line — rate-limit failure keeps
	// the "hit your limit" text, timeout failure keeps the sidecar message.
	var foundRate, foundTimeout bool
	for _, r := range rep.FailedRuns {
		if strings.Contains(r.ErrorMessage, "hit your limit") {
			foundRate = true
		}
		if strings.Contains(r.ErrorMessage, "activeDeadlineSeconds") {
			foundTimeout = true
		}
	}
	if !foundRate {
		t.Errorf("expected rate-limit error message in FailedRuns: %+v", rep.FailedRuns)
	}
	if !foundTimeout {
		t.Errorf("expected timeout sidecar message in FailedRuns: %+v", rep.FailedRuns)
	}
}

// TestBuildEmpty covers the "no data yet" path: a repo whose loop directory
// has never been populated must not error, just return zero counts.
func TestBuildEmpty(t *testing.T) {
	dataDir := t.TempDir()
	store := seedStore(t, "demo")
	now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)

	opts := Options{Since: now.Add(-3 * 24 * time.Hour), Until: now}
	rep, err := Build(context.Background(), store, dataDir, opts)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if rep.TotalRuns != 0 || rep.Successes != 0 || rep.Failures != 0 {
		t.Errorf("expected zero counts, got %+v", rep)
	}
	if len(rep.TopRetried) != 0 || len(rep.TopExpensive) != 0 {
		t.Errorf("expected empty top-N lists, got %+v / %+v", rep.TopRetried, rep.TopExpensive)
	}
}

// TestFormatTextRendersReport asserts the human-facing text renders every
// section of a populated report — a smoke test on the labels so a caller
// (`agentloop retro`) does not silently lose one.
func TestFormatTextRendersReport(t *testing.T) {
	rep := &Report{
		Since:            time.Date(2026, 7, 16, 0, 0, 0, 0, time.UTC),
		Until:            time.Date(2026, 7, 19, 0, 0, 0, 0, time.UTC),
		TotalRuns:        3,
		Successes:        1,
		Failures:         2,
		TotalCostUSD:     1.5,
		EstimatedCostUSD: 1.6,
		TotalInputTokens: 1000, TotalOutputTokens: 200,
		PeakContextUsed: 50_000,
		Issues: []IssueSummary{
			{Loop: "demo", Number: 1, Runs: 2, Failures: 1, Successes: 1},
		},
		TopRetried: []IssueSummary{
			{Loop: "demo", Number: 1, Runs: 2, Failures: 1, Successes: 1},
		},
		TopExpensive: []RunSummary{
			{Loop: "demo", IssueNumber: 1, RunName: "run-20260718T120000.000000000Z",
				CostUSD: 1.5, InputTokens: 800, OutputTokens: 100, EndTime: time.Now()},
		},
		FailedRuns: []RunSummary{
			{Loop: "demo", IssueNumber: 1, RunName: "run-20260718T130000.000000000Z",
				EndTime:      time.Date(2026, 7, 18, 13, 0, 5, 0, time.UTC),
				ErrorMessage: "Long line " + strings.Repeat("x", 200),
				FailureClass: FailureClassRateLimit},
		},
		FailureClasses: []FailureClassCount{{Class: FailureClassRateLimit, Count: 1}},
	}
	var buf bytes.Buffer
	if err := FormatText(&buf, rep); err != nil {
		t.Fatalf("FormatText: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"Retro window:",
		"Runs:",
		"Failure classes:",
		"rate_limit",
		"Top retried issues:",
		"demo#1",
		"Most expensive successful runs:",
		"Failed runs (newest first):",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("expected %q in output:\n%s", want, out)
		}
	}
	// Long error line must be truncated to maxErrorMessageWidth.
	if strings.Contains(out, strings.Repeat("x", 200)) {
		t.Errorf("expected long error line to be truncated:\n%s", out)
	}
}

// TestFormatTextEmpty asserts a report with no runs still renders a clear
// message rather than a blank body.
func TestFormatTextEmpty(t *testing.T) {
	rep := &Report{Since: time.Now().Add(-24 * time.Hour), Until: time.Now()}
	var buf bytes.Buffer
	if err := FormatText(&buf, rep); err != nil {
		t.Fatalf("FormatText: %v", err)
	}
	if !strings.Contains(buf.String(), "no runs in window") {
		t.Errorf("expected empty marker, got:\n%s", buf.String())
	}
}

// TestParseSince covers the flag parser: bare Go duration, "Nd", "Nw",
// invalid inputs and the empty-input fallback.
func TestParseSince(t *testing.T) {
	fb := 3 * 24 * time.Hour
	cases := map[string]struct {
		in      string
		want    time.Duration
		wantErr bool
	}{
		"empty falls back":  {in: "", want: fb},
		"days":              {in: "3d", want: 3 * 24 * time.Hour},
		"weeks":             {in: "1w", want: 7 * 24 * time.Hour},
		"go duration hours": {in: "72h", want: 72 * time.Hour},
		"mixed go duration": {in: "1h30m", want: 90 * time.Minute},
		"negative rejected": {in: "-1h", wantErr: true},
		"garbage rejected":  {in: "banana", wantErr: true},
		"days with garbage": {in: "xd", wantErr: true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := ParseSince(c.in, fb)
			if c.wantErr {
				if err == nil {
					t.Errorf("expected error, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

// TestClassifyFailureFallsBackToStartFailure covers the branch where the
// output.json parse returned Success=false and no error message, so the
// classifier drops through to start-failure.json for a verdict.
func TestClassifyFailureFallsBackToStartFailure(t *testing.T) {
	dataDir := t.TempDir()
	store := seedStore(t, "demo")
	now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
	writeRun(t, dataDir, runFixture{
		loopName: "demo", issue: 4,
		start:   now.Add(-2 * time.Hour),
		end:     now.Add(-1 * time.Hour),
		success: false,
		startFail: &startFailureOnDisk{
			Reason:  "Evicted",
			Message: "Pod was evicted",
			Kind:    "infra",
		},
	})
	rep, err := Build(context.Background(), store, dataDir, Options{Since: now.Add(-24 * time.Hour), Until: now})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.FailedRuns) != 1 {
		t.Fatalf("FailedRuns = %+v", rep.FailedRuns)
	}
	if rep.FailedRuns[0].FailureClass != FailureClassInfra {
		t.Errorf("class = %q, want infra", rep.FailedRuns[0].FailureClass)
	}
	if !strings.Contains(rep.FailedRuns[0].ErrorMessage, "evicted") {
		t.Errorf("error message = %q, want to mention Pod eviction", rep.FailedRuns[0].ErrorMessage)
	}
}

// TestClassifyOOMFromSidecar covers issue #1175: a worker OOM-killed leaves a
// start-failure.json with Kind:"oom", and the retro must bucket it in its own
// FailureClassOOM rather than folding it into crash/infra — an OOM is a
// memory-sizing signal, not a code fault.
func TestClassifyOOMFromSidecar(t *testing.T) {
	dataDir := t.TempDir()
	store := seedStore(t, "demo")
	now := time.Date(2026, 8, 25, 12, 0, 0, 0, time.UTC)
	writeRun(t, dataDir, runFixture{
		loopName: "demo", issue: 1095,
		start:   now.Add(-2 * time.Hour),
		end:     now.Add(-1 * time.Hour),
		success: false,
		startFail: &startFailureOnDisk{
			Reason:  "OOMKilled",
			Message: "Container worker was OOM-killed (exit 137)",
			Kind:    "oom",
		},
	})
	rep, err := Build(context.Background(), store, dataDir, Options{Since: now.Add(-24 * time.Hour), Until: now})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.FailedRuns) != 1 {
		t.Fatalf("FailedRuns = %+v", rep.FailedRuns)
	}
	if rep.FailedRuns[0].FailureClass != FailureClassOOM {
		t.Errorf("class = %q, want oom", rep.FailedRuns[0].FailureClass)
	}
}

// TestClassifyTimeoutFromSidecar covers issue #974: a worker killed at the Job
// deadline leaves a crashed, result-less output.json that classifyFailure would
// otherwise bucket as a generic crash. The run watchdog's errorKind:"timeout"
// verdict in run-stats.json is authoritative, so the run must land in the
// timeout class — with its accumulated tokens intact — and pull the human
// message from the start-failure.json handleTimeout wrote alongside.
func TestClassifyTimeoutFromSidecar(t *testing.T) {
	dataDir := t.TempDir()
	store := seedStore(t, "sharedinbox")
	now := time.Date(2026, 7, 27, 20, 0, 0, 0, time.UTC)

	writeRun(t, dataDir, runFixture{
		loopName: "sharedinbox", issue: 418,
		start:     now.Add(-40 * time.Minute),
		end:       now.Add(-10 * time.Minute),
		success:   false,
		errorKind: "timeout",
		inputTok:  4200, outputTok: 190, contextUsed: 169808, costUSD: 9.48,
		// A stream cut short mid-flight: JSON produced, no terminal result and
		// no error — classifyFailure alone would call this a crash.
		output: `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"usage_update","used":169808,"size":200000}}}` + "\n",
		startFail: &startFailureOnDisk{
			EndTime: now.Add(-10 * time.Minute),
			Reason:  "DeadlineExceeded",
			Message: "worker exceeded the Job runtime budget and was terminated mid-run",
			Kind:    "timeout",
			Timeout: true,
		},
	})

	rep, err := Build(context.Background(), store, dataDir, Options{Since: now.Add(-24 * time.Hour), Until: now})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.FailedRuns) != 1 {
		t.Fatalf("FailedRuns = %+v", rep.FailedRuns)
	}
	fr := rep.FailedRuns[0]
	if fr.FailureClass != FailureClassTimeout {
		t.Errorf("class = %q, want timeout (not crash)", fr.FailureClass)
	}
	if fr.InputTokens != 4200 || fr.OutputTokens != 190 {
		t.Errorf("tokens = %d/%d, want 4200/190 preserved", fr.InputTokens, fr.OutputTokens)
	}
	if !strings.Contains(fr.ErrorMessage, "runtime budget") {
		t.Errorf("error message = %q, want the timeout reason", fr.ErrorMessage)
	}
	var gotClasses = map[string]int{}
	for _, fc := range rep.FailureClasses {
		gotClasses[fc.Class] = fc.Count
	}
	if gotClasses[FailureClassTimeout] != 1 {
		t.Errorf("timeout count = %d, want 1; classes = %+v", gotClasses[FailureClassTimeout], rep.FailureClasses)
	}
	if gotClasses[FailureClassCrash] != 0 {
		t.Errorf("crash count = %d, want 0 (the timeout must not bucket as crash)", gotClasses[FailureClassCrash])
	}
}

// TestBuildByModel is issue #975: runs group by the effective model recorded in
// run-stats.json, and runs with no model bucket under ModelUnknown so the pre-
// change sidecars still tally. The 200k vs 1M head-room question is answerable
// once the model rides alongside contextUsed in each bucket.
func TestBuildByModel(t *testing.T) {
	store := seedStore(t, "sharedinbox")
	dataDir := t.TempDir()
	now := time.Date(2026, 7, 27, 20, 0, 0, 0, time.UTC)

	// Two Sonnet (200k) runs, one killed; one Opus (1M) success; one legacy run
	// with no model recorded.
	writeRun(t, dataDir, runFixture{
		loopName: "sharedinbox", issue: 418,
		start: now.Add(-90 * time.Minute), end: now.Add(-60 * time.Minute),
		success: false, model: "claude-sonnet-4-5", contextUsed: 169808,
	})
	writeRun(t, dataDir, runFixture{
		loopName: "sharedinbox", issue: 375,
		start: now.Add(-80 * time.Minute), end: now.Add(-55 * time.Minute),
		success: true, model: "claude-sonnet-4-5", contextUsed: 100000,
		inputTok: 1000, outputTok: 500,
	})
	writeRun(t, dataDir, runFixture{
		loopName: "sharedinbox", issue: 406,
		start: now.Add(-70 * time.Minute), end: now.Add(-50 * time.Minute),
		success: true, model: "claude-opus-4-8", contextUsed: 285113,
		inputTok: 2000, outputTok: 800,
	})
	writeRun(t, dataDir, runFixture{
		loopName: "sharedinbox", issue: 999,
		start: now.Add(-40 * time.Minute), end: now.Add(-30 * time.Minute),
		success: true, contextUsed: 50000,
	})

	opts := Options{Since: now.Add(-3 * 24 * time.Hour), Until: now}
	rep, err := Build(context.Background(), store, dataDir, opts)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	byModel := make(map[string]ModelSummary)
	for _, ms := range rep.ByModel {
		byModel[ms.Model] = ms
	}
	if len(byModel) != 3 {
		t.Fatalf("ByModel has %d buckets, want 3: %+v", len(byModel), rep.ByModel)
	}
	// Sonnet: 2 runs (1 ok, 1 fail), peak context 169808.
	sonnet := byModel["claude-sonnet-4-5"]
	if sonnet.Runs != 2 || sonnet.Successes != 1 || sonnet.Failures != 1 {
		t.Errorf("sonnet = %+v, want runs=2 ok=1 fail=1", sonnet)
	}
	if sonnet.PeakContextUsed != 169808 {
		t.Errorf("sonnet PeakContextUsed = %d, want 169808", sonnet.PeakContextUsed)
	}
	// Opus: 1 success.
	opus := byModel["claude-opus-4-8"]
	if opus.Runs != 1 || opus.Successes != 1 {
		t.Errorf("opus = %+v, want runs=1 ok=1", opus)
	}
	// The legacy modelless run buckets under ModelUnknown.
	unknown := byModel[ModelUnknown]
	if unknown.Runs != 1 {
		t.Errorf("%s = %+v, want runs=1", ModelUnknown, unknown)
	}
	// Sorted by Runs desc: Sonnet (2 runs) leads.
	if rep.ByModel[0].Model != "claude-sonnet-4-5" {
		t.Errorf("ByModel[0] = %q, want claude-sonnet-4-5 (most runs)", rep.ByModel[0].Model)
	}
}

// TestClassifyFailureStderrOnlyRateLimit pins the #792 half of the retro
// classifier. A run whose output.json carries only acpx's startup wrapper and
// whose stderr names an Anthropic quota reset is parked as a rate-limit hit by
// the loop runner; the retro must count it in the same bucket, or the one class
// it exists to measure is under-reported as "transient" (the wrapper matches
// agent.TransientError).
//
// It also pins the two limits on that fallback, which must stay in step with
// loop.rateLimitFailure: a substantive error keeps its own class even when a
// stale quota line is still in the tail, and auth still wins the tie.
func TestClassifyFailureStderrOnlyRateLimit(t *testing.T) {
	const wrapper = "Session queue owner failed to start for session b3b30f91"
	const quota = "You've hit your limit · resets 9am (UTC)\n"

	cases := []struct {
		name   string
		res    agent.Result
		stderr string
		want   string
	}{
		{
			name:   "startup wrapper with the quota on stderr",
			res:    agent.Result{ErrorMessage: wrapper},
			stderr: "[acpx] starting session\n" + quota,
			want:   FailureClassRateLimit,
		},
		{
			name:   "result-less crash with the quota on stderr",
			res:    agent.Result{Crashed: true},
			stderr: quota,
			want:   FailureClassRateLimit,
		},
		{
			name:   "startup wrapper with a non-quota cause stays transient",
			res:    agent.Result{ErrorMessage: wrapper},
			stderr: "EACCES: permission denied, mkdir '/home/agent/.acpx/queues'\n",
			want:   FailureClassTransient,
		},
		{
			name:   "a substantive error is not reclassified by a stale quota line",
			res:    agent.Result{ErrorMessage: "tool 'bash' exited with status 2"},
			stderr: quota,
			want:   FailureClassOther,
		},
		{
			name:   "auth wins over a quota line on stderr",
			res:    agent.Result{ErrorMessage: "Failed to authenticate. API Error: 401"},
			stderr: quota,
			want:   FailureClassAuth,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(runDir, agent.StderrFile), []byte(tc.stderr), 0o644); err != nil {
				t.Fatal(err)
			}
			if got := classifyFailure(tc.res, runDir); got != tc.want {
				t.Errorf("classifyFailure = %q, want %q", got, tc.want)
			}
		})
	}
}
