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
// Diagnostics / PodInfo to return a fixed WorkerDiagnostics — the other
// methods panic if touched so a misconfigured test is caught immediately.
type stubDispatcher struct {
	diag    agent.WorkerDiagnostics
	diagErr error

	// podInfo mirrors diag for the lightweight PodInfo path (issue #704).
	// When zero-valued, PodInfo returns the same value as Diagnostics but
	// with the log/events fields cleared, which is what the real
	// JobDispatcher would do.
	podInfo    agent.WorkerDiagnostics
	podInfoErr error
	usePodInfo bool
}

func (stubDispatcher) Start(context.Context, agent.Issue, agent.StartSpec) (lock.Info, error) {
	panic("stubDispatcher.Start not implemented")
}

func (stubDispatcher) Live(lock.Info) bool { panic("stubDispatcher.Live not implemented") }

func (stubDispatcher) Classify(context.Context, lock.Info) (agent.StartFailure, bool, error) {
	panic("stubDispatcher.Classify not implemented")
}

func (stubDispatcher) Adopt(context.Context) (map[int]lock.Info, error) {
	panic("stubDispatcher.Adopt not implemented")
}

func (stubDispatcher) Cleanup(context.Context, lock.Info) error {
	panic("stubDispatcher.Cleanup not implemented")
}

func (d stubDispatcher) Diagnostics(context.Context, lock.Info) (agent.WorkerDiagnostics, error) {
	return d.diag, d.diagErr
}

func (d stubDispatcher) PodInfo(context.Context, lock.Info) (agent.WorkerDiagnostics, error) {
	if d.usePodInfo {
		return d.podInfo, d.podInfoErr
	}
	// Default to the same identifying fields Diagnostics would return,
	// stripped of the log/events. Mirrors the real JobDispatcher's split.
	base := d.diag
	base.PodLog = nil
	base.PodLogTruncated = false
	base.Events = nil
	return base, d.diagErr
}

// TestWriteRunStatsRoundTrip verifies the per-run sidecar persists the four
// fields downstream consumers rely on: EndTime (UTC), Success and the token
// counters. The Web UI's token overview and the collapsed timeline both decode
// this file directly, so the JSON layout is a stable contract.
func TestWriteRunStatsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 6, 7, 9, 41, 0, 0, time.UTC)

	writeRunStats(dir, agent.Result{InputTokens: 1234, OutputTokens: 567}, true, now)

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
}

// TestWriteWorkerDiagnosticsPersistsLogAndEvents verifies the helper writes
// both sidecars into the run directory, appends a "[truncated]" marker when
// the dispatcher reported a truncated log, and swallows Dispatcher errors so
// the run's outcome is never flipped by a diagnostics-collection failure.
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
	if !strings.HasPrefix(string(logBody), "hello\nworld\n") {
		t.Errorf("worker-pod.log missing the captured log tail: %s", logBody)
	}
	if !strings.Contains(string(logBody), "[truncated]") {
		t.Errorf("worker-pod.log should carry a truncation marker: %s", logBody)
	}

	eventsBody, err := os.ReadFile(filepath.Join(dir, WorkerPodEventsFile))
	if err != nil {
		t.Fatalf("read worker-pod-events.txt: %v", err)
	}
	if !strings.Contains(string(eventsBody), "BackoffLimitExceeded") {
		t.Errorf("worker-pod-events.txt missing the Job event: %s", eventsBody)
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

// TestWriteWorkerDiagnosticsAlsoWritesPodInfo verifies the failure-path
// helper writes worker-pod-info.json from the same Diagnostics payload so
// the per-run Web UI can render its "Kubernetes" info box on failed runs
// without a second Pod fetch (issue #704).
func TestWriteWorkerDiagnosticsAlsoWritesPodInfo(t *testing.T) {
	dir := t.TempDir()
	d := stubDispatcher{diag: agent.WorkerDiagnostics{
		Namespace:      "agentloop",
		PodName:        "worker-1",
		ContainerName:  "worker",
		ContainerImage: "ghcr.io/example/worker:v1",
		NodeName:       "node-a",
	}}
	writeWorkerDiagnostics(context.Background(), dir, d, lock.Info{Match: "worker-job"})

	body, err := os.ReadFile(filepath.Join(dir, WorkerPodInfoFile))
	if err != nil {
		t.Fatalf("read worker-pod-info.json: %v", err)
	}
	var got workerPodInfo
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Namespace != "agentloop" || got.PodName != "worker-1" ||
		got.ContainerName != "worker" || got.NodeName != "node-a" ||
		got.ContainerImage != "ghcr.io/example/worker:v1" {
		t.Errorf("worker-pod-info.json mismatched: %+v", got)
	}
}

// TestWriteWorkerPodInfoWritesSidecar verifies the success-path helper
// persists worker-pod-info.json from Dispatcher.PodInfo without touching the
// log/events sidecars (issue #704).
func TestWriteWorkerPodInfoWritesSidecar(t *testing.T) {
	dir := t.TempDir()
	d := stubDispatcher{
		usePodInfo: true,
		podInfo: agent.WorkerDiagnostics{
			Namespace:      "agentloop",
			PodName:        "worker-ok",
			ContainerName:  "worker",
			ContainerImage: "ghcr.io/example/worker:v2",
			NodeName:       "node-b",
		},
	}
	writeWorkerPodInfo(context.Background(), dir, d, lock.Info{Match: "worker-job"})

	body, err := os.ReadFile(filepath.Join(dir, WorkerPodInfoFile))
	if err != nil {
		t.Fatalf("read worker-pod-info.json: %v", err)
	}
	var got workerPodInfo
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.PodName != "worker-ok" || got.NodeName != "node-b" ||
		got.ContainerImage != "ghcr.io/example/worker:v2" {
		t.Errorf("worker-pod-info.json mismatched: %+v", got)
	}
	// The success-path helper must not write the diagnostics sidecars.
	if _, err := os.Stat(filepath.Join(dir, WorkerPodLogFile)); err == nil {
		t.Errorf("worker-pod.log should not be written by writeWorkerPodInfo")
	}
	if _, err := os.Stat(filepath.Join(dir, WorkerPodEventsFile)); err == nil {
		t.Errorf("worker-pod-events.txt should not be written by writeWorkerPodInfo")
	}
}

// TestWriteWorkerPodInfoSkipsEmptyPayload guards against the sidecar being
// written when every field is empty — e.g. the local test dispatcher, or a
// GC'd Pod. The Web UI then hides the "Kubernetes" box entirely.
func TestWriteWorkerPodInfoSkipsEmptyPayload(t *testing.T) {
	dir := t.TempDir()
	d := stubDispatcher{usePodInfo: true}
	writeWorkerPodInfo(context.Background(), dir, d, lock.Info{Match: "worker-job"})
	if _, err := os.Stat(filepath.Join(dir, WorkerPodInfoFile)); err == nil {
		t.Errorf("worker-pod-info.json should be absent when PodInfo has no fields to record")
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
