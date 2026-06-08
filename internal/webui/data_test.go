package webui

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/meta"
)

func TestClassify(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name        string
		iv          IssueView
		ciGateLabel string
		want        IssuePhase
	}{
		{
			name: "live lock dominates everything",
			iv:   IssueView{HasLock: true, LockLive: true, Result: &agent.Result{Success: true}},
			want: PhaseRunning,
		},
		{
			name: "stale lock surfaces even with a successful prior run",
			iv:   IssueView{HasLock: true, LockLive: false, Result: &agent.Result{Success: true}},
			want: PhaseStale,
		},
		{
			name: "no runs yet is idle",
			iv:   IssueView{},
			want: PhaseIdle,
		},
		{
			name:        "success with CI gate and live session is awaiting CI",
			iv:          IssueView{HasSession: true, Result: &agent.Result{Success: true}, HasLatestRun: true, LatestRunStart: now.Add(-time.Minute)},
			ciGateLabel: "loop/code-ci-pending",
			want:        PhaseAwaitingCI,
		},
		{
			name:        "success without a CI gate is just done",
			iv:          IssueView{HasSession: true, Result: &agent.Result{Success: true}},
			ciGateLabel: "",
			want:        PhaseDone,
		},
		{
			name: "success with CI gate but no session has moved on (done)",
			iv:   IssueView{HasSession: false, Result: &agent.Result{Success: true}},
			// even with a CI gate, a cleared session means cleanup already ran
			ciGateLabel: "loop/code-ci-pending",
			want:        PhaseDone,
		},
		{
			name: "fresh failure is failed-24h",
			iv: IssueView{
				HasLatestRun:   true,
				LatestRunStart: now.Add(-2 * time.Hour),
				Result:         &agent.Result{ErrorMessage: "boom"},
			},
			want: PhaseFailed24h,
		},
		{
			name: "old failure drops out of the 24h window",
			iv: IssueView{
				HasLatestRun:   true,
				LatestRunStart: now.Add(-48 * time.Hour),
				Result:         &agent.Result{ErrorMessage: "boom"},
			},
			want: PhaseIdle,
		},
		{
			name: "crashed run counts as failure when fresh",
			iv: IssueView{
				HasLatestRun:   true,
				LatestRunStart: now.Add(-time.Hour),
				Result:         &agent.Result{Crashed: true},
			},
			want: PhaseFailed24h,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := classify(c.iv, c.ciGateLabel, now); got != c.want {
				t.Errorf("classify = %d, want %d", got, c.want)
			}
		})
	}
}

func TestSummaryHealth(t *testing.T) {
	cases := []struct {
		name string
		s    SummaryView
		want string
	}{
		{"empty stays green", SummaryView{}, "green"},
		{"running goes amber", SummaryView{Running: 1}, "amber"},
		{"awaiting CI goes amber", SummaryView{AwaitingCI: 1}, "amber"},
		{"failure wins over running", SummaryView{Running: 1, Failed24h: 1}, "red"},
		{"stale lock is red", SummaryView{StaleLocks: 1}, "red"},
		{"done only is green", SummaryView{Done: 42}, "green"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.s.Health(); got != c.want {
				t.Errorf("Health() = %q, want %q", got, c.want)
			}
		})
	}
}

// TestSummariesEndToEnd builds a loop on disk with a handful of issues that
// each exercise a different bucket, then asserts both the per-loop and
// aggregated counts.
func TestSummariesEndToEnd(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()

	// One loop with two prompts: "code" gates on CI, "plan" does not.
	if err := os.MkdirAll(filepath.Join(loopDir, "demo", "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "config.yaml"),
		[]byte("repoURL: https://example.com/x/y\nusernames: [alice]\ndefaultPrompts: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "prompts", "plan.md"),
		[]byte("---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-in-process\noutputLabel: loop/plan-done\n---\nplan body\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "prompts", "code.md"),
		[]byte("---\ninputLabel: loop/code\ninProcessLabel: loop/code-in-process\noutputLabel: loop/code-done\nciGateLabel: loop/code-ci-pending\n---\ncode body\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// Issue 1: fresh failure under the plan prompt — Failed24h.
	writeIssue(t, dataDir, "demo", 1, issueFixture{
		prompt:    "plan",
		runStart:  now.Add(-2 * time.Hour),
		runOutput: `{"jsonrpc":"2.0","id":2,"error":{"message":"boom"}}` + "\n",
	})
	// Issue 2: successful plan run, no CI gate → Done.
	writeIssue(t, dataDir, "demo", 2, issueFixture{
		prompt:    "plan",
		session:   "agentloop-r-issue-2",
		runStart:  now.Add(-3 * time.Hour),
		runOutput: stopReasonResult("end_turn"),
	})
	// Issue 3: successful code run with session still set → AwaitingCI.
	writeIssue(t, dataDir, "demo", 3, issueFixture{
		prompt:    "code",
		session:   "agentloop-r-issue-3",
		runStart:  now.Add(-15 * time.Minute),
		runOutput: stopReasonResult("end_turn"),
	})
	// Issue 4: lock pointing at the live test process → Running.
	writeIssue(t, dataDir, "demo", 4, issueFixture{
		prompt: "code",
		lock:   liveLockInfo(t),
	})
	// Issue 5: old failure outside the 24h window → Idle, not counted.
	writeIssue(t, dataDir, "demo", 5, issueFixture{
		prompt:    "plan",
		runStart:  now.Add(-48 * time.Hour),
		runOutput: `{"jsonrpc":"2.0","id":2,"error":{"message":"old"}}` + "\n",
	})

	d := NewData(loopDir, dataDir)
	perLoop, total, err := d.Summaries(now)
	if err != nil {
		t.Fatalf("Summaries: %v", err)
	}
	got, ok := perLoop["demo"]
	if !ok {
		t.Fatalf("no summary for demo; got %v", perLoop)
	}
	want := SummaryView{
		Total: 5, Running: 1, AwaitingCI: 1, Failed24h: 1, Done: 1,
		LatestRunStart: now.Add(-15 * time.Minute),
	}
	if got != want {
		t.Errorf("perLoop[demo] = %+v, want %+v", got, want)
	}
	if total != want {
		t.Errorf("total = %+v, want %+v", total, want)
	}
	if got.Health() != "red" {
		t.Errorf("Health() = %q, want red", got.Health())
	}
}

// TestIssueNumbersMatchesIssues asserts the lightweight IssueNumbers helper
// returns the same ascending ordering Issues() uses, so the issue detail
// page's previous/next nav can rely on it without paying the per-issue meta
// cost.
func TestIssueNumbersMatchesIssues(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(loopDir, "demo", "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "config.yaml"),
		[]byte("repoURL: https://example.com/x/y\nusernames: [alice]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "prompts", "plan.md"),
		[]byte("---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-in-process\noutputLabel: loop/plan-done\n---\nBody.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Seed several issues out of order on disk to make sure the helper sorts
	// rather than returning ReadDir's traversal order.
	for _, n := range []int{99, 7, 42, 3} {
		dir := filepath.Join(dataDir, "demo", "issues", strconv.Itoa(n)+MetaSuffix)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// A stray non-meta directory must be ignored.
	if err := os.MkdirAll(filepath.Join(dataDir, "demo", "issues", "scratch"), 0o755); err != nil {
		t.Fatal(err)
	}

	d := NewData(loopDir, dataDir)
	nums, err := d.IssueNumbers("demo")
	if err != nil {
		t.Fatalf("IssueNumbers: %v", err)
	}
	want := []int{3, 7, 42, 99}
	if len(nums) != len(want) {
		t.Fatalf("IssueNumbers = %v, want %v", nums, want)
	}
	for i, n := range want {
		if nums[i] != n {
			t.Errorf("IssueNumbers[%d] = %d, want %d", i, nums[i], n)
		}
	}

	// Cross-check the ordering against Issues().
	issues, err := d.Issues("demo", time.Now())
	if err != nil {
		t.Fatalf("Issues: %v", err)
	}
	if len(issues) != len(nums) {
		t.Fatalf("Issues count = %d, IssueNumbers count = %d", len(issues), len(nums))
	}
	for i := range issues {
		if issues[i].Number != nums[i] {
			t.Errorf("ordering drift at %d: Issues=%d IssueNumbers=%d",
				i, issues[i].Number, nums[i])
		}
	}

	// A loop with no issues directory returns nil without error.
	if got, err := d.IssueNumbers("missing"); err != nil || got != nil {
		t.Errorf("missing loop: got=%v err=%v, want nil/nil", got, err)
	}
}

func TestSummaryBadge(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		s         SummaryView
		wantKind  string
		wantCount int
	}{
		{
			name:     "empty summary is stale",
			s:        SummaryView{},
			wantKind: "stale",
		},
		{
			name:     "old activity outside the window is stale",
			s:        SummaryView{Total: 1, Done: 1, LatestRunStart: now.Add(-8 * 24 * time.Hour)},
			wantKind: "stale",
		},
		{
			name:      "recent successful run is idle",
			s:         SummaryView{Total: 1, Done: 1, LatestRunStart: now.Add(-time.Hour)},
			wantKind:  "idle",
			wantCount: 1,
		},
		{
			name:      "awaiting CI counts toward idle",
			s:         SummaryView{Total: 2, AwaitingCI: 1, Done: 1, LatestRunStart: now.Add(-time.Hour)},
			wantKind:  "idle",
			wantCount: 2,
		},
		{
			name:      "live agent goes active",
			s:         SummaryView{Total: 1, Running: 1, LatestRunStart: now.Add(-time.Minute)},
			wantKind:  "active",
			wantCount: 1,
		},
		{
			name:      "active wins over old idle history",
			s:         SummaryView{Total: 3, Running: 2, Done: 1, LatestRunStart: now.Add(-time.Minute)},
			wantKind:  "active",
			wantCount: 2,
		},
		{
			name:      "fresh failure goes failing",
			s:         SummaryView{Total: 1, Failed24h: 1, LatestRunStart: now.Add(-2 * time.Hour)},
			wantKind:  "failing",
			wantCount: 1,
		},
		{
			name:      "stale lock counts as failing",
			s:         SummaryView{Total: 1, StaleLocks: 1, LatestRunStart: now.Add(-time.Minute)},
			wantKind:  "failing",
			wantCount: 1,
		},
		{
			name:      "failing wins over active",
			s:         SummaryView{Total: 2, Running: 1, Failed24h: 1, LatestRunStart: now.Add(-time.Minute)},
			wantKind:  "failing",
			wantCount: 1,
		},
		{
			name:      "failed + stale locks sum together",
			s:         SummaryView{Total: 3, Failed24h: 2, StaleLocks: 1, LatestRunStart: now.Add(-time.Hour)},
			wantKind:  "failing",
			wantCount: 3,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := c.s.Badge(now)
			if got.Kind != c.wantKind || got.Count != c.wantCount {
				t.Errorf("Badge() = %+v, want {Kind:%q Count:%d}", got, c.wantKind, c.wantCount)
			}
		})
	}
}

// issueFixture is the on-disk state for one synthetic NNNN.meta directory.
type issueFixture struct {
	prompt    string
	session   string
	runStart  time.Time
	runOutput string
	lock      *lock.Info
}

func writeIssue(t *testing.T, dataDir, loopName string, n int, f issueFixture) {
	t.Helper()
	metaDir := filepath.Join(dataDir, loopName, "issues", strconv.Itoa(n)+MetaSuffix)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	store := meta.New(metaDir)
	if f.prompt != "" {
		if err := store.Set("prompt", f.prompt); err != nil {
			t.Fatal(err)
		}
	}
	if f.session != "" {
		if err := store.Set("session", f.session); err != nil {
			t.Fatal(err)
		}
	}
	if !f.runStart.IsZero() {
		runDir, err := store.CreateRun(f.runStart)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(f.runOutput), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if f.lock != nil {
		if err := lock.Write(filepath.Join(metaDir, "agent.lock"), *f.lock); err != nil {
			t.Fatal(err)
		}
	}
}

// liveLockInfo returns a lock.Info pointing at the running test process. The
// match string is taken from /proc/self/cmdline so lock.Live considers the
// process alive at read time.
func liveLockInfo(t *testing.T) *lock.Info {
	t.Helper()
	cmdline, err := os.ReadFile("/proc/self/cmdline")
	if err != nil {
		t.Skipf("cannot read /proc/self/cmdline: %v", err)
	}
	parts := strings.Split(strings.TrimRight(string(cmdline), "\x00"), "\x00")
	if len(parts) == 0 || parts[0] == "" {
		t.Skip("empty /proc/self/cmdline")
	}
	// The test binary path always contains ".test" — use it as a substring
	// match that survives Go's per-package test binary naming.
	match := parts[0]
	if !strings.Contains(match, ".test") {
		// Fall back to the basename so the substring is still distinctive.
		match = filepath.Base(match)
	}
	pid := os.Getpid()
	info := lock.Info{PID: pid, Match: match}
	if start, ok := lock.ProcStarttime(pid); ok {
		info.Start = start
	}
	if !lock.Live(info) {
		t.Skipf("could not construct a live lock for pid=%d match=%q", pid, match)
	}
	return &info
}

// stopReasonResult builds the minimal ACP JSON-RPC stream that ParseResult
// treats as a successful run.
func stopReasonResult(reason string) string {
	return `{"jsonrpc":"2.0","id":2,"result":{"stopReason":"` + reason + `"}}` + "\n"
}
