package loop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	forges "github.com/git-pkgs/forge"
	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
)

// stubDispatcher is a minimal Dispatcher used by summary tests that only need
// Diagnostics to return a fixed WorkerDiagnostics — the other methods panic if
// touched so a misconfigured test is caught immediately.
type stubDispatcher struct {
	diag    agent.WorkerDiagnostics
	diagErr error
}

func (stubDispatcher) Start(context.Context, agent.Issue, agent.StartSpec) (lock.Info, error) {
	panic("stubDispatcher.Start not implemented")
}

func (stubDispatcher) Live(lock.Info) bool { panic("stubDispatcher.Live not implemented") }

func (stubDispatcher) Classify(context.Context, lock.Info) (agent.StartFailure, bool, error) {
	panic("stubDispatcher.Classify not implemented")
}

func (stubDispatcher) WatchdogGrace() time.Duration { return 0 }

func (stubDispatcher) Adopt(context.Context) (map[int]lock.Info, error) {
	panic("stubDispatcher.Adopt not implemented")
}

func (stubDispatcher) Cleanup(context.Context, lock.Info) error {
	panic("stubDispatcher.Cleanup not implemented")
}

func (d stubDispatcher) Diagnostics(context.Context, lock.Info) (agent.WorkerDiagnostics, error) {
	return d.diag, d.diagErr
}

// TestWriteRunStatsRoundTrip verifies the per-run sidecar persists the four
// fields downstream consumers rely on: EndTime (UTC), Success and the token
// counters. The Web UI's token overview and the collapsed timeline both decode
// this file directly, so the JSON layout is a stable contract.
func TestWriteRunStatsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 6, 7, 9, 41, 0, 0, time.UTC)

	writeRunStats(dir, agent.Result{InputTokens: 1234, OutputTokens: 567}, true, false, false, now)

	data, err := os.ReadFile(filepath.Join(dir, "run-stats.json"))
	if err != nil {
		t.Fatalf("read run-stats.json: %v", err)
	}
	var got runStats
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !got.EndTime.Equal(now) {
		t.Errorf("EndTime = %s, want %s", got.EndTime, now)
	}
	if got.InputTokens != 1234 {
		t.Errorf("InputTokens = %d, want 1234", got.InputTokens)
	}
	if got.OutputTokens != 567 {
		t.Errorf("OutputTokens = %d, want 567", got.OutputTokens)
	}
	if !got.Success {
		t.Errorf("Success = false, want true")
	}
	if got.RateLimited {
		t.Errorf("RateLimited = true on a successful run, want false")
	}
	// A successful run must not carry an errorKind — the field only makes
	// sense on failures and appearing on a green run would confuse retro
	// tooling that groups by classification.
	if got.ErrorKind != "" {
		t.Errorf("ErrorKind = %q on a successful run, want empty", got.ErrorKind)
	}
	// Raw bytes: `success:true` must be present and no `errorKind` key at
	// all, so old sidecar consumers see the same JSON shape they always did
	// (issue #941).
	if !strings.Contains(string(data), `"success":true`) {
		t.Errorf("run-stats.json missing success:true, got %s", data)
	}
	if strings.Contains(string(data), `"errorKind"`) {
		t.Errorf("run-stats.json for a successful run must omit errorKind, got %s", data)
	}
}

// TestWriteRunStatsRateLimitedPersistsFlag guards the wire between finishOne's
// rateLimitWait classification and the timeline classifier: a quota-blocked run
// must land in run-stats.json with RateLimited=true so the per-issue timeline
// can render "agent run rate-limited" instead of "agent run failed"
// (issue #938).
func TestWriteRunStatsRateLimitedPersistsFlag(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 7, 19, 10, 0, 0, 0, time.UTC)

	writeRunStats(dir, agent.Result{}, false, true, false, now)

	data, err := os.ReadFile(filepath.Join(dir, "run-stats.json"))
	if err != nil {
		t.Fatalf("read run-stats.json: %v", err)
	}
	var got runStats
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Success {
		t.Errorf("Success = true, want false for a rate-limited run")
	}
	if !got.RateLimited {
		t.Errorf("RateLimited = false, want true")
	}
}

// TestWriteRunStatsRecordsErrorKind covers the failure-classification field
// added in issue #941: a rate-limit finish records the ACP-reported errorKind
// verbatim, a crash with no ACP signal falls back to "other", and both variants
// still decode alongside the existing token / EndTime fields.
func TestWriteRunStatsRecordsErrorKind(t *testing.T) {
	now := time.Date(2026, 6, 7, 9, 41, 0, 0, time.UTC)

	cases := []struct {
		name string
		res  agent.Result
		want string
	}{
		{
			name: "rate_limit preserves the ACP errorKind",
			res:  agent.Result{ErrorKind: "rate_limit", ErrorMessage: "You've hit your limit"},
			want: "rate_limit",
		},
		{
			name: "authentication_failed preserves the ACP errorKind",
			res:  agent.Result{ErrorKind: "authentication_failed"},
			want: "authentication_failed",
		},
		{
			name: "crash with no ACP classification falls back to other",
			res:  agent.Result{},
			want: "other",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeRunStats(dir, tc.res, false, false, false, now)

			data, err := os.ReadFile(filepath.Join(dir, "run-stats.json"))
			if err != nil {
				t.Fatalf("read run-stats.json: %v", err)
			}
			var got runStats
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if got.Success {
				t.Errorf("Success = true, want false")
			}
			if got.ErrorKind != tc.want {
				t.Errorf("ErrorKind = %q, want %q", got.ErrorKind, tc.want)
			}
		})
	}
}

// TestWriteRunStatsRecordsTimeout covers issue #974: a run the watchdog killed
// at the Job deadline (handleTimeout passes timeout=true) records
// errorKind:"timeout" — distinct from the generic "other" a crash falls back
// to — and preserves whatever tokens the killed run accumulated before SIGTERM
// instead of zeroing them.
func TestWriteRunStatsRecordsTimeout(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 7, 27, 19, 44, 29, 0, time.UTC)

	writeRunStats(dir, agent.Result{InputTokens: 4200, OutputTokens: 190, ContextUsed: 169808, CostUSD: 9.48}, false, false, true, now)

	data, err := os.ReadFile(filepath.Join(dir, "run-stats.json"))
	if err != nil {
		t.Fatalf("read run-stats.json: %v", err)
	}
	var got runStats
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Success {
		t.Errorf("Success = true, want false")
	}
	if got.ErrorKind != "timeout" {
		t.Errorf("ErrorKind = %q, want timeout", got.ErrorKind)
	}
	if got.InputTokens != 4200 || got.OutputTokens != 190 {
		t.Errorf("tokens = %d/%d, want 4200/190 (a timeout must not zero them)", got.InputTokens, got.OutputTokens)
	}
	if got.CostUSD != 9.48 {
		t.Errorf("CostUSD = %v, want 9.48", got.CostUSD)
	}
}

// TestReadRunStatsBackCompatOldSidecar guards the promise that a run-stats.json
// written before the ErrorKind field existed still decodes cleanly: the reader
// used by the collapsed timeline (readRunStats) must not choke on the absence
// of the new key, and the missing field must surface as an empty string.
func TestReadRunStatsBackCompatOldSidecar(t *testing.T) {
	dir := t.TempDir()
	// Verbatim shape from the issue description — the "failed rate-limit run"
	// snapshot from before the field existed.
	legacy := `{"endTime":"2026-06-07T09:41:00Z","inputTokens":0,"outputTokens":0,"cachedReadTokens":0,"cachedWriteTokens":0,"totalTokens":0,"contextUsed":0,"contextSize":0,"costUSD":0,"success":false}`
	if err := os.WriteFile(filepath.Join(dir, "run-stats.json"), []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}

	got, ok, err := readRunStats(dir)
	if err != nil {
		t.Fatalf("readRunStats: %v", err)
	}
	if !ok {
		t.Fatalf("readRunStats: ok = false, want true")
	}
	if got.Success {
		t.Errorf("Success = true, want false")
	}
	if got.ErrorKind != "" {
		t.Errorf("ErrorKind = %q, want empty on a legacy sidecar", got.ErrorKind)
	}
}

// TestWriteWorkerDiagnosticsPersistsLogAndEvents verifies the helper writes
// both sidecars into the run directory, prepends an "[earlier output
// truncated]" marker when the dispatcher reported a truncated (tail-captured)
// log, and swallows Dispatcher errors so the run's outcome is never flipped by
// a diagnostics-collection failure.
func TestWriteWorkerDiagnosticsPersistsLogAndEvents(t *testing.T) {
	dir := t.TempDir()
	d := stubDispatcher{diag: agent.WorkerDiagnostics{
		PodName:         "worker-1",
		ContainerName:   "worker",
		PodLog:          []byte("hello\nworld\n"),
		PodLogTruncated: true,
		Events: []string{
			"2026-01-02T03:04:05Z  Warning  BackOff  Back-off restarting",
			"2026-01-02T03:04:10Z  Warning  BackoffLimitExceeded  Job hit the limit",
		},
	}}

	writeWorkerDiagnostics(context.Background(), dir, d, lock.Info{Match: "worker-job"})

	logBody, err := os.ReadFile(filepath.Join(dir, WorkerPodLogFile))
	if err != nil {
		t.Fatalf("read worker-pod.log: %v", err)
	}
	if !strings.Contains(string(logBody), "hello\nworld\n") {
		t.Errorf("worker-pod.log missing the captured log tail: %s", logBody)
	}
	// The marker is prepended: the tail is kept, so whatever was dropped is at
	// the start of the log.
	if !strings.HasPrefix(string(logBody), "[earlier output truncated]") {
		t.Errorf("worker-pod.log should start with a truncation marker: %s", logBody)
	}

	eventsBody, err := os.ReadFile(filepath.Join(dir, WorkerPodEventsFile))
	if err != nil {
		t.Fatalf("read worker-pod-events.txt: %v", err)
	}
	if !strings.Contains(string(eventsBody), "BackoffLimitExceeded") {
		t.Errorf("worker-pod-events.txt missing the Job event: %s", eventsBody)
	}
}

// TestWriteWorkerDiagnosticsWritesUnavailableNote verifies that when the
// dispatcher could not fetch a container log but explained why (a genuine
// log-endpoint failure), the helper records the note in worker-pod.log rather
// than leaving no file, and still writes the Events sidecar.
func TestWriteWorkerDiagnosticsWritesUnavailableNote(t *testing.T) {
	dir := t.TempDir()
	d := stubDispatcher{diag: agent.WorkerDiagnostics{
		PodName:           "worker-1",
		ContainerName:     "worker",
		PodLogUnavailable: "worker container log could not be fetched: 502 Bad Gateway",
		Events:            []string{"2026-01-02T03:04:05Z  Warning  BackOff  Back-off restarting"},
	}}

	writeWorkerDiagnostics(context.Background(), dir, d, lock.Info{Match: "worker-job"})

	logBody, err := os.ReadFile(filepath.Join(dir, WorkerPodLogFile))
	if err != nil {
		t.Fatalf("read worker-pod.log: %v", err)
	}
	if !strings.Contains(string(logBody), "could not be fetched") {
		t.Errorf("worker-pod.log should record the unavailable note: %s", logBody)
	}
	if _, err := os.Stat(filepath.Join(dir, WorkerPodEventsFile)); err != nil {
		t.Errorf("worker-pod-events.txt should still be written: %v", err)
	}
}

// TestWriteWorkerDiagnosticsNoOpOnEmptyRunDir guards against callers passing a
// zero runDir — the helper must not touch the filesystem in that case (there
// is nowhere to put the sidecars).
func TestWriteWorkerDiagnosticsNoOpOnEmptyRunDir(t *testing.T) {
	// Passing "" and a Dispatcher whose Diagnostics would panic if called;
	// the guard should short-circuit before that happens.
	d := stubDispatcher{}
	writeWorkerDiagnostics(context.Background(), "", d, lock.Info{})
}

// TestWriteWorkerDiagnosticsSwallowsDispatcherError guards against a
// Diagnostics failure flipping the run's outcome: the helper logs and moves
// on, and does not create empty sidecars for missing data.
func TestWriteWorkerDiagnosticsSwallowsDispatcherError(t *testing.T) {
	dir := t.TempDir()
	d := stubDispatcher{diagErr: os.ErrPermission}
	writeWorkerDiagnostics(context.Background(), dir, d, lock.Info{Match: "worker-job"})
	if _, err := os.Stat(filepath.Join(dir, WorkerPodLogFile)); err == nil {
		t.Errorf("worker-pod.log should be absent when Diagnostics fails with no partial output")
	}
	if _, err := os.Stat(filepath.Join(dir, WorkerPodEventsFile)); err == nil {
		t.Errorf("worker-pod-events.txt should be absent when Diagnostics fails with no partial output")
	}
}

// TestSyncIssueUILinkStripsLegacySummaryBlock guards the migration path off
// the retired "Agentloop runs" markdown table: an issue body that still
// carries the trailing summaryDelimiter + "<!-- agentloop-summary -->" block
// from an older loop version has the entire trailing section stripped on the
// next refresh, leaving only the user's text and the new managed blocks.
func TestSyncIssueUILinkStripsLegacySummaryBlock(t *testing.T) {
	f := &fakeTracker{
		issues:    map[int]*forges.Issue{},
		comments:  map[int][]string{},
		ensured:   map[string]bool{},
		labelDesc: map[string]string{},
	}
	f.add(1, "guettli", "open", "loop/plan")
	f.issues[1].Body = "Original issue body text." + summaryDelimiter +
		"<!-- agentloop-summary -->\n**Agentloop runs**\n| # | Started | ... |\n"

	runner := &Runner{
		Repo:       &config.Repo{Name: "r"},
		IssuesDir:  t.TempDir(),
		Tracker:    f,
		Now:        func() time.Time { return time.Date(2026, 6, 7, 10, 0, 0, 0, time.UTC) },
		Dispatcher: localTestDispatcher{},
	}

	ctx := context.Background()
	issue, err := f.GetIssue(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.syncIssueUILink(ctx, issue); err != nil {
		t.Fatalf("syncIssueUILink: %v", err)
	}
	updated, err := f.GetIssue(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(updated.Body, "Agentloop runs") {
		t.Errorf("legacy 'Agentloop runs' table must be stripped, got:\n%s", updated.Body)
	}
	if strings.Contains(updated.Body, "<!-- agentloop-summary -->") {
		t.Errorf("legacy summary marker must be stripped, got:\n%s", updated.Body)
	}
	if strings.Contains(updated.Body, summaryDelimiter) {
		t.Errorf("legacy summary delimiter must be stripped, got:\n%s", updated.Body)
	}
	if !strings.Contains(updated.Body, "Original issue body text.") {
		t.Errorf("user-authored body must be preserved, got:\n%s", updated.Body)
	}
}

// TestWriteRunStatsModel verifies the effective model from the ACP stream is
// persisted to the sidecar so retro can group by model without re-parsing
// output.json, and that a run with no model omits the key entirely (issue #975).
func TestWriteRunStatsModel(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 7, 27, 19, 14, 0, 0, time.UTC)

	writeRunStats(dir, agent.Result{Model: "claude-sonnet-4-5", ContextSize: 200000}, true, false, false, now)

	data, err := os.ReadFile(filepath.Join(dir, "run-stats.json"))
	if err != nil {
		t.Fatalf("read run-stats.json: %v", err)
	}
	var got runStats
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Model != "claude-sonnet-4-5" {
		t.Errorf("Model = %q, want claude-sonnet-4-5", got.Model)
	}
	if got.ContextSize != 200000 {
		t.Errorf("ContextSize = %d, want 200000", got.ContextSize)
	}

	// A modelless run must omit the key so old sidecar consumers see the same
	// shape they always did.
	dir2 := t.TempDir()
	writeRunStats(dir2, agent.Result{}, true, false, false, now)
	data2, err := os.ReadFile(filepath.Join(dir2, "run-stats.json"))
	if err != nil {
		t.Fatalf("read run-stats.json: %v", err)
	}
	if strings.Contains(string(data2), `"model"`) {
		t.Errorf("run-stats.json for a modelless run must omit model, got %s", data2)
	}
}
