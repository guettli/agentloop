package loop

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/repotrigger"
)

const testJobYAML = `name: dns-sync
on:
  paths:
    - "dns/**"
  branches:
    - main
job:
  restartPolicy: Never
  containers:
    - name: run
      image: reg.example.com/dns-sync:1
`

type capturedJob struct {
	name    string
	attempt int
	labels  map[string]string
	podSpec map[string]any
}

// repoTriggerRunner builds a hermetic Runner: opted in, a clone cache seeded
// with one job config, canned tree blobs, and a capturing dispatch hook.
func repoTriggerRunner(t *testing.T, approved map[string]string, blobs []repotrigger.Blob) (*Runner, *fakeTracker, *[]capturedJob) {
	return repoTriggerRunnerYAML(t, testJobYAML, approved, blobs)
}

func repoTriggerRunnerYAML(t *testing.T, yaml string, approved map[string]string, blobs []repotrigger.Blob) (*Runner, *fakeTracker, *[]capturedJob) {
	t.Helper()
	root := t.TempDir()
	cacheDir := filepath.Join(root, "clone-cache")
	jobsDir := filepath.Join(cacheDir, repotrigger.JobsDir)
	if err := os.MkdirAll(jobsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobsDir, "dns.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}

	f := newFake()
	captured := &[]capturedJob{}
	r := &Runner{
		Repo: &config.Repo{Name: "acme", Config: &config.Config{
			HeadBranch:        "main",
			RepoTriggeredJobs: true,
			ApprovedJobHashes: approved,
		}},
		Tracker:   f,
		IssuesDir: filepath.Join(root, "issues"),
		RepoTriggerScan: func(_ context.Context, _, _ string) ([]repotrigger.Blob, string, error) {
			return blobs, "headsha123", nil
		},
		DispatchRepoJob: func(_ context.Context, name string, attempt int, labels map[string]string, podSpec map[string]any, _ int32, _ int64) (string, error) {
			*captured = append(*captured, capturedJob{name: name, attempt: attempt, labels: labels, podSpec: podSpec})
			return fmt.Sprintf("agentloop-acme-repojob-%s-a%d", name, attempt), nil
		},
	}
	r.cloneCacheReady = true // skip the real clone.Ensure/BranchHeadSHA
	return r, f, captured
}

func approvalHashOf(t *testing.T) string {
	t.Helper()
	return repotrigger.ApprovalHash([]byte(testJobYAML))
}

func issuesWithLabel(f *fakeTracker, label string) []int {
	var out []int
	for n, is := range f.issues {
		if hasLabel(*is, label) {
			out = append(out, n)
		}
	}
	return out
}

func TestRepoTrigger_ApprovedAndChanged_Dispatches(t *testing.T) {
	ctx := context.Background()
	blobs := []repotrigger.Blob{{Path: "dns/zone.txt", SHA: "sha1"}, {Path: "src/main.go", SHA: "shaX"}}
	r, f, captured := repoTriggerRunner(t, map[string]string{"dns-sync": approvalHashOf(t)}, blobs)

	if err := r.scanRepoTriggeredJobs(ctx); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(*captured) != 1 {
		t.Fatalf("dispatched %d jobs, want 1", len(*captured))
	}
	job := (*captured)[0]
	if job.name != "dns-sync" {
		t.Errorf("job name = %q", job.name)
	}
	// Policy clamp applied: restricted SA + no auto-mounted token.
	if job.podSpec["serviceAccountName"] != repotrigger.DefaultServiceAccount {
		t.Errorf("SA = %v", job.podSpec["serviceAccountName"])
	}
	if job.podSpec["automountServiceAccountToken"] != false {
		t.Errorf("automount = %v", job.podSpec["automountServiceAccountToken"])
	}
	reqs := issuesWithLabel(f, RepoTriggerLabel)
	if len(reqs) != 1 {
		t.Fatalf("job-request issues = %d, want 1", len(reqs))
	}
	if !strings.Contains(f.issues[reqs[0]].Body, jobRequestMarker) {
		t.Error("job-request issue missing managed marker")
	}

	// Second tick with unchanged content is a no-op (dedup on persisted key).
	if err := r.scanRepoTriggeredJobs(ctx); err != nil {
		t.Fatalf("second scan: %v", err)
	}
	if len(*captured) != 1 {
		t.Errorf("second tick re-dispatched: %d", len(*captured))
	}
	if got := len(issuesWithLabel(f, RepoTriggerLabel)); got != 1 {
		t.Errorf("second tick created another issue: %d", got)
	}
}

func TestRepoTrigger_NotApproved_FilesApprovalNoDispatch(t *testing.T) {
	ctx := context.Background()
	blobs := []repotrigger.Blob{{Path: "dns/zone.txt", SHA: "sha1"}}
	r, f, captured := repoTriggerRunner(t, nil, blobs) // no pins

	if err := r.scanRepoTriggeredJobs(ctx); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(*captured) != 0 {
		t.Fatalf("dispatched %d jobs, want 0 (unapproved)", len(*captured))
	}
	appr := issuesWithLabel(f, RepoTriggerApprovalLabel)
	if len(appr) != 1 {
		t.Fatalf("approval issues = %d, want 1", len(appr))
	}
	if !strings.Contains(f.issues[appr[0]].Body, approvalHashOf(t)) {
		t.Error("approval issue should carry the content hash to pin")
	}

	// Second tick does not spam another approval issue (dedup on hash).
	if err := r.scanRepoTriggeredJobs(ctx); err != nil {
		t.Fatal(err)
	}
	if got := len(issuesWithLabel(f, RepoTriggerApprovalLabel)); got != 1 {
		t.Errorf("approval issue spammed: %d", got)
	}
}

func TestRepoTrigger_ContentChange_RedispatchesAfterApproval(t *testing.T) {
	ctx := context.Background()
	r, f, captured := repoTriggerRunner(t, map[string]string{"dns-sync": approvalHashOf(t)},
		[]repotrigger.Blob{{Path: "dns/zone.txt", SHA: "sha1"}})
	if err := r.scanRepoTriggeredJobs(ctx); err != nil {
		t.Fatal(err)
	}
	if len(*captured) != 1 {
		t.Fatalf("first dispatch count = %d", len(*captured))
	}

	// A watched file changes (new blob SHA) -> new trigger hash -> re-dispatch.
	r.RepoTriggerScan = func(_ context.Context, _, _ string) ([]repotrigger.Blob, string, error) {
		return []repotrigger.Blob{{Path: "dns/zone.txt", SHA: "sha2"}}, "headsha456", nil
	}
	if err := r.scanRepoTriggeredJobs(ctx); err != nil {
		t.Fatal(err)
	}
	if len(*captured) != 2 {
		t.Errorf("expected re-dispatch on content change, count = %d", len(*captured))
	}
	if got := len(issuesWithLabel(f, RepoTriggerLabel)); got != 2 {
		t.Errorf("expected 2 job-request issues, got %d", got)
	}
}

func TestRepoTrigger_DisabledIsNoop(t *testing.T) {
	ctx := context.Background()
	r, _, captured := repoTriggerRunner(t, map[string]string{"dns-sync": approvalHashOf(t)},
		[]repotrigger.Blob{{Path: "dns/zone.txt", SHA: "sha1"}})
	r.Repo.Config.RepoTriggeredJobs = false
	if err := r.scanRepoTriggeredJobs(ctx); err != nil {
		t.Fatal(err)
	}
	if len(*captured) != 0 {
		t.Errorf("disabled loop dispatched %d jobs", len(*captured))
	}
}

func TestRepoTrigger_BranchFilter(t *testing.T) {
	ctx := context.Background()
	r, _, captured := repoTriggerRunner(t, map[string]string{"dns-sync": approvalHashOf(t)},
		[]repotrigger.Blob{{Path: "dns/zone.txt", SHA: "sha1"}})
	r.Repo.Config.HeadBranch = "release" // config only triggers on "main"
	if err := r.scanRepoTriggeredJobs(ctx); err != nil {
		t.Fatal(err)
	}
	if len(*captured) != 0 {
		t.Errorf("branch filter should have skipped dispatch, count = %d", len(*captured))
	}
}

func TestRepoTrigger_ConfiguredServiceAccount(t *testing.T) {
	ctx := context.Background()
	r, _, captured := repoTriggerRunner(t, map[string]string{"dns-sync": approvalHashOf(t)},
		[]repotrigger.Blob{{Path: "dns/zone.txt", SHA: "sha1"}})
	r.Repo.Config.RepoJobServiceAccount = "restricted-runner"
	if err := r.scanRepoTriggeredJobs(ctx); err != nil {
		t.Fatal(err)
	}
	if len(*captured) != 1 {
		t.Fatalf("dispatch count = %d", len(*captured))
	}
	if (*captured)[0].podSpec["serviceAccountName"] != "restricted-runner" {
		t.Errorf("SA = %v, want configured override", (*captured)[0].podSpec["serviceAccountName"])
	}
}

func TestRepoTrigger_DisallowedRegistryRejected(t *testing.T) {
	ctx := context.Background()
	// The test config's image is reg.example.com/...; allow only ghcr.io.
	r, f, captured := repoTriggerRunner(t, map[string]string{"dns-sync": approvalHashOf(t)},
		[]repotrigger.Blob{{Path: "dns/zone.txt", SHA: "sha1"}})
	r.Repo.Config.RepoJobAllowedRegistries = []string{"ghcr.io/guettli/"}
	if err := r.scanRepoTriggeredJobs(ctx); err != nil {
		t.Fatal(err)
	}
	if len(*captured) != 0 {
		t.Fatalf("dispatched despite disallowed registry: %d", len(*captured))
	}
	appr := issuesWithLabel(f, RepoTriggerApprovalLabel)
	if len(appr) != 1 {
		t.Fatalf("expected a rejection/approval issue, got %d", len(appr))
	}
	if !strings.Contains(f.issues[appr[0]].Body, "registry") {
		t.Errorf("rejection issue should explain the registry violation: %s", f.issues[appr[0]].Body)
	}
}

const retryJobYAML = `name: dns-sync
on:
  paths:
    - "dns/**"
retry: 1m
job:
  restartPolicy: Never
  containers:
    - name: run
      image: reg.example.com/dns-sync:1
`

func TestRepoTrigger_SuccessClosesIssue(t *testing.T) {
	ctx := context.Background()
	blobs := []repotrigger.Blob{{Path: "dns/zone.txt", SHA: "sha1"}}
	r, f, captured := repoTriggerRunner(t, map[string]string{"dns-sync": approvalHashOf(t)}, blobs)
	if err := r.scanRepoTriggeredJobs(ctx); err != nil {
		t.Fatal(err)
	}
	req := issuesWithLabel(f, RepoTriggerLabel)[0]

	r.RepoJobPhase = func(_ context.Context, _ string) (string, error) { return jobPhaseSucceeded, nil }
	if err := r.scanRepoTriggeredJobs(ctx); err != nil {
		t.Fatal(err)
	}
	if len(*captured) != 1 {
		t.Errorf("success should not re-dispatch: %d", len(*captured))
	}
	if f.issues[req].State != "closed" {
		t.Errorf("job-request issue not closed on success: %s", f.issues[req].State)
	}
	if len(f.comments[req]) == 0 || !strings.Contains(f.comments[req][len(f.comments[req])-1], "succeeded") {
		t.Errorf("missing success comment: %v", f.comments[req])
	}
}

func TestRepoTrigger_RetryThenExhaustAndNotify(t *testing.T) {
	ctx := context.Background()
	appr := repotrigger.ApprovalHash([]byte(retryJobYAML))
	r, f, captured := repoTriggerRunnerYAML(t, retryJobYAML, map[string]string{"dns-sync": appr},
		[]repotrigger.Blob{{Path: "dns/zone.txt", SHA: "sha1"}})
	clk := time.Unix(0, 0).UTC()
	r.Now = func() time.Time { return clk }
	notifier := &recordedNotifier{}
	r.Notifier = notifier
	r.RepoJobPhase = func(_ context.Context, _ string) (string, error) { return jobPhaseFailed, nil }

	// Attempt 1.
	if err := r.scanRepoTriggeredJobs(ctx); err != nil {
		t.Fatal(err)
	}
	if len(*captured) != 1 {
		t.Fatalf("attempt 1 not dispatched: %d", len(*captured))
	}
	// Before the retry interval elapses, a failed job is not re-dispatched.
	clk = clk.Add(30 * time.Second)
	if err := r.scanRepoTriggeredJobs(ctx); err != nil {
		t.Fatal(err)
	}
	if len(*captured) != 1 {
		t.Fatalf("re-dispatched before interval: %d", len(*captured))
	}
	// Advance past the interval repeatedly until the attempt cap is hit.
	for len(*captured) < maxRepoJobAttempts {
		clk = clk.Add(2 * time.Minute)
		if err := r.scanRepoTriggeredJobs(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(*captured) != maxRepoJobAttempts {
		t.Fatalf("attempts = %d, want cap %d", len(*captured), maxRepoJobAttempts)
	}
	if (*captured)[maxRepoJobAttempts-1].attempt != maxRepoJobAttempts {
		t.Errorf("last attempt number = %d", (*captured)[maxRepoJobAttempts-1].attempt)
	}
	// One more failed tick past the interval exhausts and notifies.
	clk = clk.Add(2 * time.Minute)
	if err := r.scanRepoTriggeredJobs(ctx); err != nil {
		t.Fatal(err)
	}
	if len(*captured) != maxRepoJobAttempts {
		t.Errorf("dispatched past the cap: %d", len(*captured))
	}
	if len(notifier.calls) != 1 {
		t.Fatalf("expected exactly one failure notification, got %d", len(notifier.calls))
	}
	req := issuesWithLabel(f, RepoTriggerLabel)[0]
	if f.issues[req].State != "open" {
		t.Errorf("exhausted job-request issue should stay open for a human")
	}
	joined := strings.Join(f.comments[req], "\n")
	if !strings.Contains(joined, "giving up") {
		t.Errorf("missing exhaustion comment: %v", f.comments[req])
	}
	// A further tick must not re-notify or re-dispatch (terminal).
	clk = clk.Add(2 * time.Minute)
	if err := r.scanRepoTriggeredJobs(ctx); err != nil {
		t.Fatal(err)
	}
	if len(notifier.calls) != 1 || len(*captured) != maxRepoJobAttempts {
		t.Errorf("terminal state not stable: notifs=%d dispatches=%d", len(notifier.calls), len(*captured))
	}
}

func TestRepoTrigger_NewVersionSupersedesRunning(t *testing.T) {
	ctx := context.Background()
	r, _, captured := repoTriggerRunner(t, map[string]string{"dns-sync": approvalHashOf(t)},
		[]repotrigger.Blob{{Path: "dns/zone.txt", SHA: "sha1"}})
	r.RepoJobPhase = func(_ context.Context, _ string) (string, error) { return jobPhaseRunning, nil }
	if err := r.scanRepoTriggeredJobs(ctx); err != nil {
		t.Fatal(err)
	}
	// Content changes while attempt 1 is still running: supersede with a fresh
	// attempt 1 for the new version.
	r.RepoTriggerScan = func(_ context.Context, _, _ string) ([]repotrigger.Blob, string, error) {
		return []repotrigger.Blob{{Path: "dns/zone.txt", SHA: "sha2"}}, "headsha999", nil
	}
	if err := r.scanRepoTriggeredJobs(ctx); err != nil {
		t.Fatal(err)
	}
	if len(*captured) != 2 {
		t.Fatalf("supersede should dispatch a new attempt: %d", len(*captured))
	}
	if (*captured)[1].attempt != 1 {
		t.Errorf("superseding dispatch should be attempt 1, got %d", (*captured)[1].attempt)
	}
}

func TestRepoTrigger_StateMigrationFromFlatForm(t *testing.T) {
	r, _, _ := repoTriggerRunner(t, nil, nil)
	// Write the pre-#1212 flat {jobName: dedupKey} form.
	if err := os.WriteFile(r.repoTriggerStatePath(), []byte(`{"dns-sync":"abc123"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	state, err := r.readRepoTriggerState()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	rec, ok := state["dns-sync"]
	if !ok || rec.DedupKey != "abc123" || rec.Phase != phaseSucceeded {
		t.Fatalf("flat form not migrated: %+v", state)
	}
}

// --- push-wake short-circuit (issue #1224) ---

// promptedRunner adds a prompt to a repo-trigger Runner so a full tick has
// visible work (label ensure + input scan) to skip.
func promptedRunner(t *testing.T, approved map[string]string, blobs []repotrigger.Blob) (*Runner, *fakeTracker, *[]capturedJob) {
	t.Helper()
	r, f, captured := repoTriggerRunner(t, approved, blobs)
	r.Repo.Prompts = []*config.Prompt{{
		Name:           "plan",
		InputLabel:     "loop/plan",
		InProcessLabel: "loop/plan-in-process",
		OutputLabel:    "loop/plan-done",
		Concurrency:    1,
	}}
	f.listIssuesByLabelCalls = map[string]int{}
	// A full tick reaches adoptWorkers, which requires a dispatcher; the
	// narrowed tick never gets that far, which is itself part of the point.
	r.Dispatcher = localTestDispatcher{}
	r.SyncBranch = func(context.Context, string) error { return nil }
	r.HasCommit = func(context.Context, string, string) (bool, error) { return true, nil }
	return r, f, captured
}

// A push wake runs the repo-trigger scan and stops. The prompt lanes are the
// expensive part it must not touch — that is the whole reason push is routed
// separately rather than through the normal wake.
func TestRun_RepoTriggerOnly_RunsScanAndSkipsTheRest(t *testing.T) {
	ctx := context.Background()
	blobs := []repotrigger.Blob{{Path: "dns/zone.txt", SHA: "sha1"}}
	r, f, captured := promptedRunner(t, map[string]string{"dns-sync": approvalHashOf(t)}, blobs)
	r.RepoTriggerOnly = true

	if err := r.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(*captured) != 1 {
		t.Fatalf("dispatched %d jobs, want 1 — the scan must still run", len(*captured))
	}
	// The preflight still runs: the scan writes to the forge (it files
	// job-request issues), so it wants the same write-access verdict.
	if f.checkRepoWriteAccessCalls != 1 {
		t.Errorf("CheckRepoWriteAccess calls = %d, want 1", f.checkRepoWriteAccessCalls)
	}
	if f.ensured["loop/plan"] {
		t.Error("ensureLabels ran; a push wake must skip the label sweep")
	}
	if n := f.listIssuesByLabelCalls["loop/plan"]; n != 0 {
		t.Errorf("prompt input scanned %d times, want 0", n)
	}
	// The two labels the scan needs are created by the scan itself.
	if !f.ensured[RepoTriggerLabel] {
		t.Errorf("scan did not ensure %s", RepoTriggerLabel)
	}
}

// The same Runner without the flag must still do everything, so the
// short-circuit cannot be mistaken for a general regression.
func TestRun_WithoutRepoTriggerOnly_StillRunsTheFullTick(t *testing.T) {
	ctx := context.Background()
	blobs := []repotrigger.Blob{{Path: "dns/zone.txt", SHA: "sha1"}}
	r, f, captured := promptedRunner(t, map[string]string{"dns-sync": approvalHashOf(t)}, blobs)

	if err := r.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(*captured) != 1 {
		t.Errorf("dispatched %d jobs, want 1", len(*captured))
	}
	if !f.ensured["loop/plan"] {
		t.Error("full tick did not ensure the prompt's input label")
	}
	if n := f.listIssuesByLabelCalls["loop/plan"]; n == 0 {
		t.Error("full tick never scanned the prompt input")
	}
}

// A loop that has not opted in gets nothing from a push wake — the scan is a
// no-op and the rest is skipped, so the tick is genuinely free.
func TestRun_RepoTriggerOnly_NoOpWhenLoopNotOptedIn(t *testing.T) {
	ctx := context.Background()
	blobs := []repotrigger.Blob{{Path: "dns/zone.txt", SHA: "sha1"}}
	r, f, captured := promptedRunner(t, map[string]string{"dns-sync": approvalHashOf(t)}, blobs)
	r.Repo.Config.RepoTriggeredJobs = false
	r.RepoTriggerOnly = true

	if err := r.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(*captured) != 0 {
		t.Errorf("dispatched %d jobs, want 0", len(*captured))
	}
	if f.ensured["loop/plan"] {
		t.Error("ensureLabels ran on a narrowed tick")
	}
}

// A scan failure on a narrowed tick must surface, not be swallowed by the
// early return.
func TestRun_RepoTriggerOnly_PropagatesScanError(t *testing.T) {
	ctx := context.Background()
	r, _, _ := promptedRunner(t, map[string]string{"dns-sync": approvalHashOf(t)}, nil)
	r.RepoTriggerOnly = true
	r.RepoTriggerScan = func(_ context.Context, _, _ string) ([]repotrigger.Blob, string, error) {
		return nil, "", fmt.Errorf("boom")
	}

	err := r.Run(ctx)
	if err == nil {
		t.Fatal("want an error from the scan")
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Errorf("error = %v, want it to mention the scan failure", err)
	}
}
