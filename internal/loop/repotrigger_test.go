package loop

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	labels  map[string]string
	podSpec map[string]any
}

// repoTriggerRunner builds a hermetic Runner: opted in, a clone cache seeded
// with one job config, canned tree blobs, and a capturing dispatch hook.
func repoTriggerRunner(t *testing.T, approved map[string]string, blobs []repotrigger.Blob) (*Runner, *fakeTracker, *[]capturedJob) {
	t.Helper()
	root := t.TempDir()
	cacheDir := filepath.Join(root, "clone-cache")
	jobsDir := filepath.Join(cacheDir, repotrigger.JobsDir)
	if err := os.MkdirAll(jobsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobsDir, "dns.yaml"), []byte(testJobYAML), 0o644); err != nil {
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
		DispatchRepoJob: func(_ context.Context, name string, labels map[string]string, podSpec map[string]any, _ int32, _ int64) (string, error) {
			*captured = append(*captured, capturedJob{name: name, labels: labels, podSpec: podSpec})
			return "agentloop-acme-repojob-" + name, nil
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
