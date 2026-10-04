package webui

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/loop"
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

	d := NewData(storeFromDir(t, loopDir), dataDir)
	perLoop, total, err := d.Summaries(now)
	if err != nil {
		t.Fatalf("Summaries: %v", err)
	}
	got, ok := perLoop["demo"]
	if !ok {
		t.Fatalf("no summary for demo; got %v", perLoop)
	}
	// LatestRunStart is the freshest run start across the loop's issues — the
	// -15min code run, since the live-lock issue has no run and the -48h
	// failure is older. Powers the "stale" branch of Badge.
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
	runConfig *agent.Config // staged as acpx-config in the run dir when non-nil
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
		if f.runConfig != nil {
			if _, err := agent.WriteConfig(runDir, f.runConfig); err != nil {
				t.Fatal(err)
			}
		}
	}
	if f.lock != nil {
		if err := lock.Write(filepath.Join(metaDir, "agent.lock"), *f.lock); err != nil {
			t.Fatal(err)
		}
	}
}

// setMeta writes extra key/value pairs into an issue's meta store after
// writeIssue has created it — used to stage PR-number/URL fields the mirror
// would otherwise supply.
func setMeta(t *testing.T, dataDir, loopName string, n int, kv map[string]string) {
	t.Helper()
	metaDir := filepath.Join(dataDir, loopName, "issues", strconv.Itoa(n)+MetaSuffix)
	store := meta.New(metaDir)
	for k, v := range kv {
		if err := store.Set(k, v); err != nil {
			t.Fatalf("setMeta %s=%s: %v", k, v, err)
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
// treats as a successful run: a terminal result with the given stopReason plus
// the evidence of real work ParseResult now requires — an assistant message
// and a non-zero output-token count (issue #590). A bare stopReason with no
// message and 0 tokens is a hollow run and would classify as a failure.
func stopReasonResult(reason string) string {
	return `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done"}}}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"result":{"stopReason":"` + reason + `","usage":{"inputTokens":12,"outputTokens":8}}}` + "\n"
}

// writeRunStatsFile is a tiny test helper that writes the same on-disk
// run-stats.json layout that internal/loop writes. Kept here rather than
// importing the loop package so the data layer's tests stay free of the
// loop dependency.
func writeRunStatsFile(t *testing.T, dataDir, loopName string, issueNum int, start, end time.Time, inTokens, outTokens int) {
	t.Helper()
	writeRunStatsFileWithCache(t, dataDir, loopName, issueNum, start, end, inTokens, outTokens, 0, 0)
}

// writeRunStatsFileWithCache is the widened variant used by tests that need
// to seed the acpx 0.12+ cache-read / cache-write breakdown alongside the
// input / output tokens (issue #809). Omitting the cache fields (via
// writeRunStatsFile) exercises the "run predates the widening" path.
func writeRunStatsFileWithCache(t *testing.T, dataDir, loopName string, issueNum int, start, end time.Time, inTokens, outTokens, cachedRead, cachedWrite int) {
	t.Helper()
	writeRunStatsFileFull(t, dataDir, loopName, issueNum, start, end, inTokens, outTokens, cachedRead, cachedWrite, 0, true)
}

// writeRunStatsFileFull is the fully-parameterised variant used by tests that
// need to seed the actual per-run costUSD and the success bit (issue #942).
// Older sidecars persist success:false alongside a non-zero cost; that path is
// exercised by callers that pass success=false.
func writeRunStatsFileFull(t *testing.T, dataDir, loopName string, issueNum int, start, end time.Time, inTokens, outTokens, cachedRead, cachedWrite int, costUSD float64, success bool) {
	t.Helper()
	metaDir := filepath.Join(dataDir, loopName, "issues", strconv.Itoa(issueNum)+MetaSuffix)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	store := meta.New(metaDir)
	runDir, err := store.CreateRun(start)
	if err != nil {
		t.Fatal(err)
	}
	body := `{"endTime":"` + end.UTC().Format(time.RFC3339Nano) +
		`","inputTokens":` + strconv.Itoa(inTokens) +
		`,"outputTokens":` + strconv.Itoa(outTokens)
	if cachedRead != 0 {
		body += `,"cachedReadTokens":` + strconv.Itoa(cachedRead)
	}
	if cachedWrite != 0 {
		body += `,"cachedWriteTokens":` + strconv.Itoa(cachedWrite)
	}
	if costUSD != 0 {
		body += `,"costUSD":` + strconv.FormatFloat(costUSD, 'f', -1, 64)
	}
	body += `,"success":` + strconv.FormatBool(success) + `}`
	if err := os.WriteFile(filepath.Join(runDir, "run-stats.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestIssueRunsAccount asserts the account label from a run's staged
// acpx-config flows into RunView.Account, and that runs without that file
// (older runs, malformed config) report an empty string instead of failing
// the listing. Drives the UI surfacing requested in issue #543.
func TestIssueRunsAccount(t *testing.T) {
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
		[]byte("---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-in-process\noutputLabel: loop/plan-done\n---\nplan body\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	// Newest run carries acpx-config with an account label.
	writeIssue(t, dataDir, "demo", 7, issueFixture{
		prompt:    "plan",
		runStart:  now,
		runOutput: stopReasonResult("end_turn"),
		runConfig: &agent.Config{Agent: "claude", Account: "work@acme"},
	})
	// Append an older run with no acpx-config — the listing must still
	// succeed, with an empty Account.
	metaDir := filepath.Join(dataDir, "demo", "issues", "7"+MetaSuffix)
	if _, err := meta.New(metaDir).CreateRun(now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}

	d := NewData(storeFromDir(t, loopDir), dataDir)
	runs, total, err := d.IssueRuns("demo", 7, 0, 10)
	if err != nil {
		t.Fatalf("IssueRuns: %v", err)
	}
	if total != 2 || len(runs) != 2 {
		t.Fatalf("got total=%d runs=%d, want both 2", total, len(runs))
	}
	// runsWindow returns newest-first.
	if got := runs[0].Account; got != "work@acme" {
		t.Errorf("runs[0].Account = %q, want %q", got, "work@acme")
	}
	if got := runs[1].Account; got != "" {
		t.Errorf("runs[1].Account = %q, want empty (no acpx-config)", got)
	}
}

// TestTokenStats walks a synthetic loop with three issues whose runs span a
// few days, plus one out-of-window run that must be excluded. It asserts the
// totals, the top-N ordering, the zero-filled timeline and the IssueMirror
// title enrichment (issue #525).
func TestTokenStats(t *testing.T) {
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

	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

	// Issue 1: two runs over two days, heavy spender.
	writeRunStatsFile(t, dataDir, "demo", 1, now.Add(-72*time.Hour), now.Add(-72*time.Hour+5*time.Minute), 1000, 200)
	writeRunStatsFile(t, dataDir, "demo", 1, now.Add(-24*time.Hour), now.Add(-24*time.Hour+5*time.Minute), 500, 100)
	// Issue 2: one cheap run today.
	writeRunStatsFile(t, dataDir, "demo", 2, now.Add(-1*time.Hour), now.Add(-30*time.Minute), 100, 50)
	// Issue 3: a fat run outside the 30-day window — must be excluded.
	writeRunStatsFile(t, dataDir, "demo", 3, now.Add(-60*24*time.Hour), now.Add(-60*24*time.Hour+5*time.Minute), 99999, 99999)
	// Issue 4: a zero-token run (in-flight or infra failure) — must be excluded.
	writeRunStatsFile(t, dataDir, "demo", 4, now.Add(-2*time.Hour), now.Add(-time.Hour), 0, 0)

	d := NewData(storeFromDir(t, loopDir), dataDir)
	d.IssueMirror = func(_ string, n int, _ bool) IssueMirrorRow {
		if n == 1 {
			return IssueMirrorRow{Title: "Optimize the planner", State: "open", OK: true}
		}
		return IssueMirrorRow{}
	}

	got, err := d.TokenStats("demo", 0, now)
	if err != nil {
		t.Fatalf("TokenStats: %v", err)
	}

	if got.DaysWindow != DefaultTokenStatsDays {
		t.Errorf("DaysWindow = %d, want %d", got.DaysWindow, DefaultTokenStatsDays)
	}
	if got.TotalInput != 1600 || got.TotalOutput != 350 {
		t.Errorf("totals = (in=%d, out=%d), want (1600, 350)", got.TotalInput, got.TotalOutput)
	}
	if got.TotalRuns != 3 {
		t.Errorf("TotalRuns = %d, want 3", got.TotalRuns)
	}

	if len(got.TopIssues) != 2 {
		t.Fatalf("TopIssues len = %d, want 2 (issues 3 and 4 must be excluded); got=%+v", len(got.TopIssues), got.TopIssues)
	}
	if got.TopIssues[0].Number != 1 {
		t.Errorf("TopIssues[0].Number = %d, want 1", got.TopIssues[0].Number)
	}
	if got.TopIssues[0].Title != "Optimize the planner" {
		t.Errorf("TopIssues[0].Title = %q, want enrichment from IssueMirror", got.TopIssues[0].Title)
	}
	if got.TopIssues[0].InputTokens != 1500 || got.TopIssues[0].OutputTokens != 300 {
		t.Errorf("TopIssues[0] tokens = (in=%d, out=%d), want (1500, 300)",
			got.TopIssues[0].InputTokens, got.TopIssues[0].OutputTokens)
	}
	if got.TopIssues[0].RunCount != 2 {
		t.Errorf("TopIssues[0].RunCount = %d, want 2", got.TopIssues[0].RunCount)
	}
	if got.TopIssues[1].Number != 2 {
		t.Errorf("TopIssues[1].Number = %d, want 2", got.TopIssues[1].Number)
	}

	if len(got.Timeline) != DefaultTokenStatsDays {
		t.Fatalf("Timeline len = %d, want %d (zero-filled)", len(got.Timeline), DefaultTokenStatsDays)
	}
	// Most recent bucket is today (UTC). Index from the end so the test does
	// not depend on the precise calendar arithmetic for the 30-day window.
	today := got.Timeline[len(got.Timeline)-1]
	if today.Date != now.UTC().Format("2006-01-02") {
		t.Errorf("last bucket date = %q, want %q", today.Date, now.UTC().Format("2006-01-02"))
	}
	if today.InputTokens != 100 || today.OutputTokens != 50 {
		t.Errorf("today bucket = (in=%d, out=%d), want (100, 50)", today.InputTokens, today.OutputTokens)
	}
	day1 := got.Timeline[len(got.Timeline)-2] // yesterday
	if day1.InputTokens != 500 || day1.OutputTokens != 100 {
		t.Errorf("yesterday bucket = (in=%d, out=%d), want (500, 100)", day1.InputTokens, day1.OutputTokens)
	}
	day3 := got.Timeline[len(got.Timeline)-4]
	if day3.InputTokens != 1000 || day3.OutputTokens != 200 {
		t.Errorf("3-days-ago bucket = (in=%d, out=%d), want (1000, 200)", day3.InputTokens, day3.OutputTokens)
	}
	// A day with no runs must still be present with zero tokens.
	day2 := got.Timeline[len(got.Timeline)-3]
	if day2.InputTokens != 0 || day2.OutputTokens != 0 {
		t.Errorf("2-days-ago bucket should be zero-filled, got (in=%d, out=%d)", day2.InputTokens, day2.OutputTokens)
	}
}

// TestTokenStatsCachedTokensAggregate covers the acpx 0.12 cache breakdown
// (issue #809): a mixed workload with one cache-heavy run, one legacy run
// with no cache fields, and one zero-token run. The per-loop totals must sum
// the cache-read / cache-write tokens across only the runs that reported
// them, and the per-issue row / per-day bucket must surface the cache-read
// number so an operator can see which issue is "cheap because of the cache".
func TestTokenStatsCachedTokensAggregate(t *testing.T) {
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

	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

	// Issue 1: two acpx 0.12-shaped runs today with a large cache read/write.
	writeRunStatsFileWithCache(t, dataDir, "demo", 1, now.Add(-3*time.Hour), now.Add(-3*time.Hour+5*time.Minute), 100, 200, 5000, 400)
	writeRunStatsFileWithCache(t, dataDir, "demo", 1, now.Add(-2*time.Hour), now.Add(-2*time.Hour+5*time.Minute), 50, 300, 8000, 100)
	// Issue 2: a legacy 0.10-shaped run yesterday (no cache fields at all).
	writeRunStatsFile(t, dataDir, "demo", 2, now.Add(-25*time.Hour), now.Add(-25*time.Hour+2*time.Minute), 1000, 500)

	d := NewData(storeFromDir(t, loopDir), dataDir)

	got, err := d.TokenStats("demo", 0, now)
	if err != nil {
		t.Fatalf("TokenStats: %v", err)
	}

	if got.TotalInput != 1150 || got.TotalOutput != 1000 {
		t.Errorf("totals in/out = %d/%d, want 1150/1000", got.TotalInput, got.TotalOutput)
	}
	if got.TotalCachedRead != 13000 {
		t.Errorf("TotalCachedRead = %d, want 13000 (sum only over acpx 0.12 runs)", got.TotalCachedRead)
	}
	if got.TotalCachedWrite != 500 {
		t.Errorf("TotalCachedWrite = %d, want 500", got.TotalCachedWrite)
	}

	// Issue 1 is the cache-heavy issue and must carry both runs' cache-read
	// totals. Issue 2 (legacy) carries zero cache-read.
	if len(got.TopIssues) != 2 {
		t.Fatalf("TopIssues len = %d, want 2", len(got.TopIssues))
	}
	var issue1, issue2 TokenIssueRow
	for _, r := range got.TopIssues {
		if r.Number == 1 {
			issue1 = r
		}
		if r.Number == 2 {
			issue2 = r
		}
	}
	if issue1.CachedReadTokens != 13000 {
		t.Errorf("issue 1 CachedReadTokens = %d, want 13000", issue1.CachedReadTokens)
	}
	if issue2.CachedReadTokens != 0 {
		t.Errorf("issue 2 CachedReadTokens = %d, want 0 (legacy run)", issue2.CachedReadTokens)
	}

	// Timeline: today's bucket carries the cache-read sum from issue 1;
	// yesterday's carries zero cache-read (issue 2 predates the widening).
	today := got.Timeline[len(got.Timeline)-1]
	if today.CachedReadTokens != 13000 {
		t.Errorf("today CachedReadTokens = %d, want 13000", today.CachedReadTokens)
	}
	yesterday := got.Timeline[len(got.Timeline)-2]
	if yesterday.CachedReadTokens != 0 {
		t.Errorf("yesterday CachedReadTokens = %d, want 0 (legacy run has no cache)", yesterday.CachedReadTokens)
	}
}

// setPromptForIssue seeds the meta store's `prompt` key so the cross-loop cost
// dashboard can classify a run's phase. Mirrors what internal/loop writes when
// it dispatches a run.
func setPromptForIssue(t *testing.T, dataDir, loopName string, issueNum int, prompt string) {
	t.Helper()
	metaDir := filepath.Join(dataDir, loopName, "issues", strconv.Itoa(issueNum)+MetaSuffix)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := meta.New(metaDir).Set("prompt", prompt); err != nil {
		t.Fatal(err)
	}
}

// TestRunCostStats seeds two loops with runs spanning several phases, an
// out-of-window run and a zero-token run, and asserts the cross-loop
// leaderboard, by-loop / by-phase grouping and the zero-filled timeline
// (issue #633).
func TestRunCostStats(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()

	for _, name := range []string{"alpha", "beta"} {
		if err := os.MkdirAll(filepath.Join(loopDir, name, "prompts"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(loopDir, name, "config.yaml"),
			[]byte("repoURL: https://example.com/x/"+name+"\nusernames: [alice]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(loopDir, name, "prompts", "plan.md"),
			[]byte("---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-in-process\noutputLabel: loop/plan-done\n---\nBody.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

	// alpha: an expensive plan run and a cheap code run today.
	setPromptForIssue(t, dataDir, "alpha", 1, "plan")
	writeRunStatsFile(t, dataDir, "alpha", 1, now.Add(-2*time.Hour), now.Add(-2*time.Hour+10*time.Minute), 400_000, 20_000)
	// alpha #1 second run: a failed run with an actual recorded cost — the
	// on-disk costUSD dominates the estimate (issue #942).
	writeRunStatsFileFull(t, dataDir, "alpha", 1, now.Add(-3*time.Hour), now.Add(-3*time.Hour+2*time.Minute), 10_000, 500, 0, 0, 6.89, false)
	setPromptForIssue(t, dataDir, "alpha", 2, "code")
	writeRunStatsFile(t, dataDir, "alpha", 2, now.Add(-1*time.Hour), now.Add(-1*time.Hour+2*time.Minute), 5_000, 500)
	// beta: a moderately expensive code run yesterday.
	setPromptForIssue(t, dataDir, "beta", 3, "code")
	writeRunStatsFile(t, dataDir, "beta", 3, now.Add(-25*time.Hour), now.Add(-25*time.Hour+5*time.Minute), 100_000, 5_000)
	// Out-of-window run — must be excluded.
	setPromptForIssue(t, dataDir, "beta", 4, "plan")
	writeRunStatsFile(t, dataDir, "beta", 4, now.Add(-60*24*time.Hour), now.Add(-60*24*time.Hour+5*time.Minute), 999_999, 999_999)
	// Zero-token run — must be excluded.
	setPromptForIssue(t, dataDir, "beta", 5, "plan")
	writeRunStatsFile(t, dataDir, "beta", 5, now.Add(-3*time.Hour), now.Add(-2*time.Hour), 0, 0)

	d := NewData(storeFromDir(t, loopDir), dataDir)
	d.IssueMirror = func(_ string, n int, _ bool) IssueMirrorRow {
		if n == 1 {
			return IssueMirrorRow{Title: "Runaway planner", State: "open", OK: true}
		}
		return IssueMirrorRow{}
	}

	got, err := d.RunCostStats(0, now)
	if err != nil {
		t.Fatalf("RunCostStats: %v", err)
	}

	if got.DaysWindow != DefaultTokenStatsDays {
		t.Errorf("DaysWindow = %d, want %d", got.DaysWindow, DefaultTokenStatsDays)
	}
	if got.TotalRuns != 4 {
		t.Errorf("TotalRuns = %d, want 4 (out-of-window and zero-token excluded)", got.TotalRuns)
	}
	if got.TotalInput != 515_000 || got.TotalOutput != 26_000 {
		t.Errorf("totals = (in=%d, out=%d), want (515000, 26000)", got.TotalInput, got.TotalOutput)
	}
	// Cost = estimate(400_000/20_000) + $6.89 (recorded) +
	//        estimate(5_000/500) + estimate(100_000/5_000)
	//      = 1.5 + 6.89 + 0.0225 + 0.375 = 8.7875 (upper 8.79)
	if got.TotalCostUSD < 8.78 || got.TotalCostUSD > 8.80 {
		t.Errorf("TotalCostUSD = %.4f, want ~8.7875", got.TotalCostUSD)
	}
	// Failed subtotal: only the alpha #1 second run failed, at the recorded
	// $6.89 (not the estimate).
	if got.FailedRuns != 1 {
		t.Errorf("FailedRuns = %d, want 1", got.FailedRuns)
	}
	if got.FailedCostUSD < 6.88 || got.FailedCostUSD > 6.90 {
		t.Errorf("FailedCostUSD = %.4f, want ~6.89", got.FailedCostUSD)
	}
	// Duration = 10m + 2m (failed) + 2m + 5m = 1140s.
	if got.TotalDurationSeconds != 1140 {
		t.Errorf("TotalDurationSeconds = %d, want 1140", got.TotalDurationSeconds)
	}

	// TopRuns: the 400k-input plan run on alpha#1 must be #1.
	if len(got.TopRuns) != 4 {
		t.Fatalf("TopRuns len = %d, want 4", len(got.TopRuns))
	}
	if got.TopRuns[0].LoopName != "alpha" || got.TopRuns[0].IssueNumber != 1 {
		t.Errorf("TopRuns[0] = %+v, want the priciest run on alpha#1", got.TopRuns[0])
	}
	if got.TopRuns[0].IssueTitle != "Runaway planner" {
		t.Errorf("TopRuns[0].IssueTitle = %q, want enrichment from IssueMirror", got.TopRuns[0].IssueTitle)
	}
	// The recorded $6.89 wins over the 400k-input estimate ($1.50).
	if got.TopRuns[0].CostUSD < 6.88 || got.TopRuns[0].CostUSD > 6.90 {
		t.Errorf("TopRuns[0].CostUSD = %.4f, want ~6.89 (recorded cost, not estimate)", got.TopRuns[0].CostUSD)
	}

	// ByLoop: alpha dominates.
	if len(got.ByLoop) != 2 {
		t.Fatalf("ByLoop len = %d, want 2 (alpha + beta)", len(got.ByLoop))
	}
	if got.ByLoop[0].Key != "alpha" {
		t.Errorf("ByLoop[0].Key = %q, want alpha", got.ByLoop[0].Key)
	}
	if got.ByLoop[0].Runs != 3 {
		t.Errorf("ByLoop[0].Runs = %d, want 3", got.ByLoop[0].Runs)
	}

	// ByPhase: plan dominates.
	if len(got.ByPhase) != 2 {
		t.Fatalf("ByPhase len = %d, want 2 (plan + code)", len(got.ByPhase))
	}
	if got.ByPhase[0].Key != "plan" {
		t.Errorf("ByPhase[0].Key = %q, want plan", got.ByPhase[0].Key)
	}

	// ByIssue: alpha#1 tops the list (two runs, ~$8.39); beta#3 next; alpha#2
	// last.
	if len(got.ByIssue) != 3 {
		t.Fatalf("ByIssue len = %d, want 3", len(got.ByIssue))
	}
	if got.ByIssue[0].LoopName != "alpha" || got.ByIssue[0].IssueNumber != 1 {
		t.Errorf("ByIssue[0] = %+v, want alpha#1 as the top spender", got.ByIssue[0])
	}
	if got.ByIssue[0].Runs != 2 {
		t.Errorf("ByIssue[0].Runs = %d, want 2 (the plan run + the failed run)", got.ByIssue[0].Runs)
	}
	if got.ByIssue[0].IssueTitle != "Runaway planner" {
		t.Errorf("ByIssue[0].IssueTitle = %q, want IssueMirror enrichment", got.ByIssue[0].IssueTitle)
	}

	// Timeline: today's bucket carries the three alpha runs; yesterday's the
	// beta run; the zero-day bucket in between is zero-filled.
	if len(got.Timeline) != DefaultTokenStatsDays {
		t.Fatalf("Timeline len = %d, want %d", len(got.Timeline), DefaultTokenStatsDays)
	}
	today := got.Timeline[len(got.Timeline)-1]
	if today.Runs != 3 {
		t.Errorf("today bucket Runs = %d, want 3", today.Runs)
	}
	yesterday := got.Timeline[len(got.Timeline)-2]
	if yesterday.Runs != 1 {
		t.Errorf("yesterday bucket Runs = %d, want 1", yesterday.Runs)
	}
	if today.Date != now.UTC().Format("2006-01-02") {
		t.Errorf("today.Date = %q, want %q", today.Date, now.UTC().Format("2006-01-02"))
	}
}

// TestRunCostStatsClampsDays asserts that hand-crafted day windows are clamped
// to MaxTokenStatsDays.
func TestRunCostStatsClampsDays(t *testing.T) {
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

	d := NewData(storeFromDir(t, loopDir), dataDir)
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	got, err := d.RunCostStats(99999, now)
	if err != nil {
		t.Fatalf("RunCostStats: %v", err)
	}
	if got.DaysWindow != MaxTokenStatsDays {
		t.Errorf("DaysWindow = %d, want %d", got.DaysWindow, MaxTokenStatsDays)
	}
	if len(got.Timeline) != MaxTokenStatsDays {
		t.Errorf("Timeline len = %d, want %d", len(got.Timeline), MaxTokenStatsDays)
	}
}

// TestTokenStatsClampsDays asserts that hand-crafted day windows are clamped
// to MaxTokenStatsDays so the server cannot be tricked into bucketing an
// unbounded range.
func TestTokenStatsClampsDays(t *testing.T) {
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

	d := NewData(storeFromDir(t, loopDir), dataDir)
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	got, err := d.TokenStats("demo", 99999, now)
	if err != nil {
		t.Fatalf("TokenStats: %v", err)
	}
	if got.DaysWindow != MaxTokenStatsDays {
		t.Errorf("DaysWindow = %d, want clamp to %d", got.DaysWindow, MaxTokenStatsDays)
	}
	if len(got.Timeline) != MaxTokenStatsDays {
		t.Errorf("Timeline len = %d, want %d", len(got.Timeline), MaxTokenStatsDays)
	}
}

// minimalLoop writes the smallest valid loop config the data layer accepts: a
// repo URL, a passkey allowlist and one prompt declaring `loop/plan` as its
// input label. Used by the #552 tests where the surface under test is webhook
// stub adoption / blocked.json rendering rather than the loop config itself.
func minimalLoop(t *testing.T, loopDir, name string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(loopDir, name, "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, name, "config.yaml"),
		[]byte("repoURL: https://example.com/x/y\nusernames: [alice]\ndefaultPrompts: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, name, "prompts", "plan.md"),
		[]byte("---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-in-process\noutputLabel: loop/plan-done\n---\nBody.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestEnsureIssueStubCreatesPendingRow covers the webhook-driven visibility
// fix from #552: a stub-only meta dir surfaces as a pending row in IssuesWindow,
// so a freshly-opened ticket is visible even when the forge API is rate-limited
// and the regular ListIssuesByLabel discovery path cannot run this tick.
func TestEnsureIssueStubCreatesPendingRow(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	minimalLoop(t, loopDir, "demo")

	d := NewData(storeFromDir(t, loopDir), dataDir)
	now := time.Date(2026, 6, 28, 12, 0, 0, 0, time.UTC)
	if err := d.EnsureIssueStub("demo", 99, "fresh ticket", []string{"loop/plan"}, now); err != nil {
		t.Fatalf("EnsureIssueStub: %v", err)
	}
	issues, _, err := d.IssuesWindow("demo", 0, 50, now, IssueFilter{})
	if err != nil {
		t.Fatalf("IssuesWindow: %v", err)
	}
	if len(issues) != 1 {
		t.Fatalf("issues = %d, want 1 (stub row)", len(issues))
	}
	iv := issues[0]
	if iv.Number != 99 {
		t.Errorf("Number = %d, want 99", iv.Number)
	}
	if !iv.Stub {
		t.Error("Stub = false, want true for webhook-only row")
	}
	if iv.Title != "fresh ticket" {
		t.Errorf("Title = %q, want fresh ticket (from stub)", iv.Title)
	}
	if iv.HasLock || iv.HasLatestRun {
		t.Errorf("stub row should have no lock/run: HasLock=%v HasLatestRun=%v", iv.HasLock, iv.HasLatestRun)
	}
}

// TestEnsureIssueStubSkipsIssueWithoutInputLabel guards the policy that the
// webhook handler will not pollute the meta dir with unrelated activity in
// the repo: an issue carrying no configured InputLabel is silently ignored.
func TestEnsureIssueStubSkipsIssueWithoutInputLabel(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	minimalLoop(t, loopDir, "demo")

	d := NewData(storeFromDir(t, loopDir), dataDir)
	now := time.Date(2026, 6, 28, 12, 0, 0, 0, time.UTC)
	if err := d.EnsureIssueStub("demo", 17, "unrelated", []string{"question"}, now); err != nil {
		t.Fatalf("EnsureIssueStub: %v", err)
	}
	issues, _, err := d.IssuesWindow("demo", 0, 50, now, IssueFilter{})
	if err != nil {
		t.Fatalf("IssuesWindow: %v", err)
	}
	if len(issues) != 0 {
		t.Errorf("issues = %d, want 0 (no InputLabel match)", len(issues))
	}
}

// TestEnsureIssueStubDoesNotOverwriteAdoptedIssue verifies that a re-delivered
// webhook for an issue the loop has already adopted is a no-op: the stub
// helper must not clobber an in-flight run (#552).
func TestEnsureIssueStubDoesNotOverwriteAdoptedIssue(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	minimalLoop(t, loopDir, "demo")

	// An already-adopted issue: prompt key set, one run dir.
	now := time.Date(2026, 6, 28, 12, 0, 0, 0, time.UTC)
	writeIssue(t, dataDir, "demo", 5, issueFixture{
		prompt:    "plan",
		runStart:  now.Add(-time.Minute),
		runOutput: stopReasonResult("end_turn"),
	})

	d := NewData(storeFromDir(t, loopDir), dataDir)
	if err := d.EnsureIssueStub("demo", 5, "stale-replay", []string{"loop/plan"}, now); err != nil {
		t.Fatalf("EnsureIssueStub: %v", err)
	}
	issues, _, err := d.IssuesWindow("demo", 0, 50, now, IssueFilter{})
	if err != nil {
		t.Fatalf("IssuesWindow: %v", err)
	}
	if len(issues) != 1 {
		t.Fatalf("issues = %d, want 1", len(issues))
	}
	iv := issues[0]
	if iv.Stub {
		t.Error("Stub = true, want false for an already-adopted issue")
	}
	if iv.Prompt != "plan" {
		t.Errorf("Prompt = %q, want plan (adoption state must survive a re-delivered webhook)", iv.Prompt)
	}
}

// TestReadIssueSurfacesBlocked verifies the loop-written blocked.json is
// exposed on IssueView so the SPA can render the per-issue badge that
// explains why an idle row is held back (#552).
func TestReadIssueSurfacesBlocked(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	minimalLoop(t, loopDir, "demo")

	now := time.Date(2026, 6, 28, 12, 0, 0, 0, time.UTC)
	metaDir := filepath.Join(dataDir, "demo", "issues", "8"+MetaSuffix)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	st := meta.New(metaDir)
	if err := st.WriteBlocked(meta.Blocked{
		Reason:     "rate-limited",
		Detail:     "forge rate-limited while listing loop/plan",
		Until:      now.Add(10 * time.Minute),
		ObservedAt: now,
	}); err != nil {
		t.Fatalf("WriteBlocked: %v", err)
	}

	d := NewData(storeFromDir(t, loopDir), dataDir)
	issues, _, err := d.IssuesWindow("demo", 0, 50, now, IssueFilter{})
	if err != nil {
		t.Fatalf("IssuesWindow: %v", err)
	}
	if len(issues) != 1 {
		t.Fatalf("issues = %d, want 1", len(issues))
	}
	iv := issues[0]
	if iv.BlockedReason != "rate-limited" {
		t.Errorf("BlockedReason = %q, want rate-limited", iv.BlockedReason)
	}
	if iv.BlockedDetail == "" {
		t.Error("BlockedDetail empty; expected the loop's listing detail")
	}
	if !iv.BlockedUntil.Equal(now.Add(10 * time.Minute)) {
		t.Errorf("BlockedUntil = %v, want %v", iv.BlockedUntil, now.Add(10*time.Minute))
	}
}

// TestReadIssueSurfacesCodePRCIStatus verifies the code-pr-ci-status meta
// key written by the CI-gate / auto-merge polls is exposed on IssueView so
// the SPA can render a "CI running / green / failed" chip next to the code
// PR link (issue #920). An issue with no verdict recorded returns an empty
// string so the SPA renders no chip.
func TestReadIssueSurfacesCodePRCIStatus(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	minimalLoop(t, loopDir, "demo")

	now := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)

	// Issue 8 has a recorded verdict.
	metaDir8 := filepath.Join(dataDir, "demo", "issues", "8"+MetaSuffix)
	if err := os.MkdirAll(metaDir8, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := meta.New(metaDir8).Set("code-pr-ci-status", "pending"); err != nil {
		t.Fatalf("Set: %v", err)
	}

	// Issue 9 has no verdict on disk.
	metaDir9 := filepath.Join(dataDir, "demo", "issues", "9"+MetaSuffix)
	if err := os.MkdirAll(metaDir9, 0o755); err != nil {
		t.Fatal(err)
	}

	d := NewData(storeFromDir(t, loopDir), dataDir)
	issues, _, err := d.IssuesWindow("demo", 0, 50, now, IssueFilter{})
	if err != nil {
		t.Fatalf("IssuesWindow: %v", err)
	}
	byNum := map[int]IssueView{}
	for _, iv := range issues {
		byNum[iv.Number] = iv
	}
	if got := byNum[8].CodePRCIStatus; got != "pending" {
		t.Errorf("issue 8 CodePRCIStatus = %q, want %q", got, "pending")
	}
	if got := byNum[9].CodePRCIStatus; got != "" {
		t.Errorf("issue 9 CodePRCIStatus = %q, want empty (no verdict recorded)", got)
	}
}

// bodyUpdatingPlanLoop writes a loop whose plan prompt rewrites the issue body
// (updateIssueBody: true), matching the built-in plan prompt. Needed by the
// open-questions test because openPlanQuestions only inspects UpdateIssueBody
// prompts (issue #1001).
func bodyUpdatingPlanLoop(t *testing.T, loopDir, name string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(loopDir, name, "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, name, "config.yaml"),
		[]byte("repoURL: https://example.com/x/y\nusernames: [alice]\ndefaultPrompts: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, name, "prompts", "plan.md"),
		[]byte("---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-in-process\noutputLabel: loop/plan-done\nupdateIssueBody: true\n---\nBody.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, name, "prompts", "code.md"),
		[]byte("---\ninputLabel: loop/code\ninProcessLabel: loop/code-in-process\noutputLabel: loop/code-done\n---\nBody.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestReadIssueSurfacesOpenQuestions verifies the stage-aware OpenQuestions
// flag (issue #1001): a plan block that still lists a `## Questions` item is
// actionable only while the issue is parked in the plan prompt's own stage. An
// issue that has moved on to code-done — even though its body still carries the
// historical questions — reports false so the SPA hides the answer form.
func TestReadIssueSurfacesOpenQuestions(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	bodyUpdatingPlanLoop(t, loopDir, "demo")

	now := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)
	for _, n := range []int{8, 9} {
		metaDir := filepath.Join(dataDir, "demo", "issues", strconv.Itoa(n)+MetaSuffix)
		if err := os.MkdirAll(metaDir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	planBody := "<!-- agentloop:plan -->\n## Summary\n\nPlan text.\n\n## Questions\n\n1. Which vendor?\n<!-- /agentloop:plan -->\n\nIssue text.\n"
	labelsFor := map[int][]string{
		8: {"loop/plan-done"}, // parked in the plan stage → actionable
		9: {"loop/code-done"}, // moved on to coding → historical only
	}
	d := NewData(storeFromDir(t, loopDir), dataDir)
	d.IssueMirror = func(_ string, n int, _ bool) IssueMirrorRow {
		return IssueMirrorRow{Labels: labelsFor[n], Body: planBody, Title: "t", State: "open", OK: true}
	}

	issues, _, err := d.IssuesWindow("demo", 0, 50, now, IssueFilter{})
	if err != nil {
		t.Fatalf("IssuesWindow: %v", err)
	}
	byNum := map[int]IssueView{}
	for _, iv := range issues {
		byNum[iv.Number] = iv
	}
	// The LIST path deliberately leaves this zero: OpenQuestions is derived
	// from the body and rendered only by the issue detail page, so computing it
	// per issue per event sweep was pure waste (issue #1452). Pinned so the
	// omission stays deliberate rather than becoming an accident.
	if byNum[8].OpenQuestions || byNum[9].OpenQuestions {
		t.Error("list path should not compute OpenQuestions; it is detail-only")
	}

	// The DETAIL path, which is what the SPA reads, still computes it.
	for _, tc := range []struct {
		number int
		want   bool
		why    string
	}{
		{8, true, "loop/plan-done still carries open questions"},
		{9, false, "loop/code-done has moved on; questions are historical"},
	} {
		det, err := d.Issue("demo", tc.number, now)
		if err != nil {
			t.Fatalf("Issue(%d): %v", tc.number, err)
		}
		if det.OpenQuestions != tc.want {
			t.Errorf("issue %d OpenQuestions = %v, want %v (%s)", tc.number, det.OpenQuestions, tc.want, tc.why)
		}
	}
}

// TestReadIssueSurfacesHasPlanDiff verifies HasPlanDiff (issue #1042) is true
// only when an earlier plan revision was snapshotted via planPrevBodyKey. The
// SPA gates the "Plan diff" link on it, so an issue with no prior revision
// (nothing to diff) must report false.
func TestReadIssueSurfacesHasPlanDiff(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	minimalLoop(t, loopDir, "demo")

	now := time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)
	for _, n := range []int{12, 13} {
		metaDir := filepath.Join(dataDir, "demo", "issues", strconv.Itoa(n)+MetaSuffix)
		if err := os.MkdirAll(metaDir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Issue 13 has a prior plan revision recorded → HasPlanDiff true. Issue 12
	// has none → false.
	metaDir13 := filepath.Join(dataDir, "demo", "issues", "13"+MetaSuffix)
	if err := meta.New(metaDir13).Set(loop.PlanPrevBodyKey, "previous plan text"); err != nil {
		t.Fatal(err)
	}

	d := NewData(storeFromDir(t, loopDir), dataDir)
	issues, _, err := d.IssuesWindow("demo", 0, 50, now, IssueFilter{})
	if err != nil {
		t.Fatalf("IssuesWindow: %v", err)
	}
	byNum := map[int]IssueView{}
	for _, iv := range issues {
		byNum[iv.Number] = iv
	}
	if byNum[12].HasPlanDiff {
		t.Error("issue 12 (no prior revision) HasPlanDiff = true, want false")
	}
	if !byNum[13].HasPlanDiff {
		t.Error("issue 13 (prior revision recorded) HasPlanDiff = false, want true")
	}
}

// TestReadIssueSurfacesPRState verifies the plan- and code-PR lifecycle
// state resolved via Data.PRState is exposed on IssueView so the SPA can
// render an open/merged/closed badge in the issue list's PR column (issue
// #926). Fields are populated only when the callback reports ok, so an
// issue with a PR number but no mirror row (or a Data with no PRState
// callback wired, as on the read-only `serve` command) leaves them empty.
func TestReadIssueSurfacesPRState(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	minimalLoop(t, loopDir, "demo")

	now := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)

	// Issue 10 has both a plan PR and a code PR recorded.
	metaDir10 := filepath.Join(dataDir, "demo", "issues", "10"+MetaSuffix)
	if err := os.MkdirAll(metaDir10, 0o755); err != nil {
		t.Fatal(err)
	}
	m10 := meta.New(metaDir10)
	if err := m10.Set("plan-pr-number", "101"); err != nil {
		t.Fatalf("Set plan-pr-number: %v", err)
	}
	if err := m10.Set("plan-pr-url", "https://forge.example/pr/101"); err != nil {
		t.Fatalf("Set plan-pr-url: %v", err)
	}
	if err := m10.Set("code-pr-number", "202"); err != nil {
		t.Fatalf("Set code-pr-number: %v", err)
	}
	if err := m10.Set("code-pr-url", "https://forge.example/pr/202"); err != nil {
		t.Fatalf("Set code-pr-url: %v", err)
	}

	// Issue 11 has only a plan PR recorded, and the mirror does not know it
	// yet (callback returns ok=false) — the state field must stay empty.
	metaDir11 := filepath.Join(dataDir, "demo", "issues", "11"+MetaSuffix)
	if err := os.MkdirAll(metaDir11, 0o755); err != nil {
		t.Fatal(err)
	}
	m11 := meta.New(metaDir11)
	if err := m11.Set("plan-pr-number", "303"); err != nil {
		t.Fatalf("Set plan-pr-number: %v", err)
	}
	if err := m11.Set("plan-pr-url", "https://forge.example/pr/303"); err != nil {
		t.Fatalf("Set plan-pr-url: %v", err)
	}

	// Wire a stub PRState callback that reports "open" for the plan PR on
	// issue 10 and "merged" for its code PR — the other PR numbers return
	// ok=false to exercise the "mirror not yet synced" branch.
	d := NewData(storeFromDir(t, loopDir), dataDir)
	d.PRState = func(loop string, prNumber int) (string, bool) {
		if loop != "demo" {
			return "", false
		}
		switch prNumber {
		case 101:
			return "open", true
		case 202:
			return "merged", true
		}
		return "", false
	}

	issues, _, err := d.IssuesWindow("demo", 0, 50, now, IssueFilter{})
	if err != nil {
		t.Fatalf("IssuesWindow: %v", err)
	}
	byNum := map[int]IssueView{}
	for _, iv := range issues {
		byNum[iv.Number] = iv
	}
	if got, want := byNum[10].PlanPRState, "open"; got != want {
		t.Errorf("issue 10 PlanPRState = %q, want %q", got, want)
	}
	if got, want := byNum[10].CodePRState, "merged"; got != want {
		t.Errorf("issue 10 CodePRState = %q, want %q", got, want)
	}
	if got := byNum[11].PlanPRState; got != "" {
		t.Errorf("issue 11 PlanPRState = %q, want empty (mirror has no row)", got)
	}

	// Re-read without a PRState callback (as on `agentloop serve`) — the
	// PR-number/URL fields still populate, but the state fields stay empty.
	d.PRState = nil
	issues, _, err = d.IssuesWindow("demo", 0, 50, now, IssueFilter{})
	if err != nil {
		t.Fatalf("IssuesWindow: %v", err)
	}
	byNum = map[int]IssueView{}
	for _, iv := range issues {
		byNum[iv.Number] = iv
	}
	if got := byNum[10].PlanPRNumber; got != 101 {
		t.Errorf("issue 10 PlanPRNumber = %d, want 101 (still read from meta)", got)
	}
	if got := byNum[10].PlanPRState; got != "" {
		t.Errorf("issue 10 PlanPRState = %q with no PRState callback, want empty", got)
	}
	if got := byNum[10].CodePRState; got != "" {
		t.Errorf("issue 10 CodePRState = %q with no PRState callback, want empty", got)
	}
}

// TestRunSurfacesStartFailure asserts that a run directory carrying a
// start-failure.json sidecar plus a captured stderr feeds a Failure-reason
// view + stderr tail through Data.Run — the Web UI's diagnostic surface for
// runs that never produced output (issue #602). The stderr tail is asserted
// twice: once short (no truncation) and once past the cap so StderrTruncated
// flips to true and only the trailing bytes survive.
func TestRunSurfacesStartFailure(t *testing.T) {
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
		[]byte("---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-in-process\noutputLabel: loop/plan-done\n---\nplan body\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	metaDir := filepath.Join(dataDir, "demo", "issues", "7"+MetaSuffix)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	store := meta.New(metaDir)
	runDir, err := store.CreateRun(now)
	if err != nil {
		t.Fatal(err)
	}
	sfBody := `{"endTime":"` + now.UTC().Format(time.RFC3339Nano) +
		`","reason":"ImagePullBackOff","message":"Back-off pulling image","agentStarted":false,"timeout":false,"kind":"infra"}`
	if err := os.WriteFile(filepath.Join(runDir, "start-failure.json"), []byte(sfBody), 0o644); err != nil {
		t.Fatal(err)
	}
	stderrShort := "boom: worker aborted\nline2\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.StderrFile), []byte(stderrShort), 0o644); err != nil {
		t.Fatal(err)
	}

	runName := runDirName(now)
	d := NewData(storeFromDir(t, loopDir), dataDir)
	rd, err := d.Run("demo", 7, runName)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rd.StartFailure == nil {
		t.Fatal("StartFailure = nil, want populated")
	}
	if got := rd.StartFailure.Reason; got != "ImagePullBackOff" {
		t.Errorf("StartFailure.Reason = %q, want ImagePullBackOff", got)
	}
	if got := rd.StartFailure.Kind; got != "infra" {
		t.Errorf("StartFailure.Kind = %q, want infra", got)
	}
	if rd.StartFailure.AgentStarted {
		t.Error("StartFailure.AgentStarted = true, want false")
	}
	if !rd.HasStderr {
		t.Error("HasStderr = false, want true (stderr on disk)")
	}
	if rd.StderrTail != stderrShort {
		t.Errorf("StderrTail = %q, want %q", rd.StderrTail, stderrShort)
	}
	if rd.StderrTruncated {
		t.Error("StderrTruncated = true, want false for a short stderr")
	}

	// Overwrite stderr with a payload larger than the cap and re-read to
	// exercise the truncation branch.
	big := strings.Repeat("A", runFailureTailBytes+512)
	if err := os.WriteFile(filepath.Join(runDir, agent.StderrFile), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	rd, err = d.Run("demo", 7, runName)
	if err != nil {
		t.Fatalf("Run (large stderr): %v", err)
	}
	if !rd.StderrTruncated {
		t.Error("StderrTruncated = false, want true when stderr exceeds the cap")
	}
	if got := len(rd.StderrTail); got != runFailureTailBytes {
		t.Errorf("len(StderrTail) = %d, want %d", got, runFailureTailBytes)
	}
}

// TestRunAbsentStartFailure asserts that a run directory with no
// start-failure.json (the healthy case) leaves RunDetail.StartFailure nil
// and does not fabricate a stderr tail from an empty file.
func TestRunAbsentStartFailure(t *testing.T) {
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
		[]byte("---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-in-process\noutputLabel: loop/plan-done\n---\nplan body\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	writeIssue(t, dataDir, "demo", 8, issueFixture{
		prompt:    "plan",
		runStart:  now,
		runOutput: stopReasonResult("end_turn"),
	})

	d := NewData(storeFromDir(t, loopDir), dataDir)
	rd, err := d.Run("demo", 8, runDirName(now))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rd.StartFailure != nil {
		t.Errorf("StartFailure = %+v, want nil", rd.StartFailure)
	}
	if rd.StderrTail != "" || rd.StderrTruncated {
		t.Errorf("StderrTail=%q Truncated=%v, want empty/false", rd.StderrTail, rd.StderrTruncated)
	}
}

// TestRunModelDetails asserts that Run surfaces the effective model (from the
// ACP stream in output.json) plus the tool, vendor, requested model and
// account derived from the run's staged acpx-config (issue #987). A run with
// no acpx-config leaves the config-derived fields empty rather than failing.
func TestRunModelDetails(t *testing.T) {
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
		[]byte("---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-in-process\noutputLabel: loop/plan-done\n---\nplan body\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// output.json binds the session to an effective model that differs from
	// the one the config requested — the motivating case for issue #987.
	output := `{"jsonrpc":"2.0","id":1,"result":{"sessionId":"s1","models":{"currentModelId":"claude-opus-4-8"}}}` + "\n" +
		stopReasonResult("end_turn")

	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	writeIssue(t, dataDir, "demo", 9, issueFixture{
		prompt:    "plan",
		runStart:  now,
		runOutput: output,
		runConfig: &agent.Config{
			Agent:      "claude",
			PromptArgs: []string{"--model", "claude-sonnet-4-5"},
			Account:    "work@acme",
		},
	})

	d := NewData(storeFromDir(t, loopDir), dataDir)
	rd, err := d.Run("demo", 9, runDirName(now))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rd.Result == nil {
		t.Fatal("Result = nil, want populated")
	}
	if got := rd.Result.Model; got != "claude-opus-4-8" {
		t.Errorf("Result.Model = %q, want claude-opus-4-8", got)
	}
	if got := rd.Agent; got != "claude" {
		t.Errorf("Agent = %q, want claude", got)
	}
	if got := rd.Vendor; got != "Anthropic" {
		t.Errorf("Vendor = %q, want Anthropic", got)
	}
	if got := rd.RequestedModel; got != "claude-sonnet-4-5" {
		t.Errorf("RequestedModel = %q, want claude-sonnet-4-5", got)
	}
	if got := rd.Account; got != "work@acme" {
		t.Errorf("Account = %q, want work@acme", got)
	}

	// A run with no staged acpx-config leaves the config-derived fields empty
	// without failing the lookup — older runs predate the dispatcher staging.
	now2 := now.Add(time.Hour)
	writeIssue(t, dataDir, "demo", 10, issueFixture{
		prompt:    "plan",
		runStart:  now2,
		runOutput: stopReasonResult("end_turn"),
	})
	rd2, err := d.Run("demo", 10, runDirName(now2))
	if err != nil {
		t.Fatalf("Run (no config): %v", err)
	}
	if rd2.Agent != "" || rd2.Vendor != "" || rd2.RequestedModel != "" || rd2.Account != "" {
		t.Errorf("config-derived fields = %q/%q/%q/%q, want all empty",
			rd2.Agent, rd2.Vendor, rd2.RequestedModel, rd2.Account)
	}
}

// TestVendorForAgent covers the known-agent mapping, the title-cased fallback
// for unknown tools (so the field is meaningful for any acpx tool) and the
// empty-agent case.
func TestVendorForAgent(t *testing.T) {
	cases := []struct{ agent, want string }{
		{"claude", "Anthropic"},
		{"codex", "OpenAI"},
		{"gemini", "Google"},
		{"grok", "Grok"},
		{"", ""},
	}
	for _, c := range cases {
		if got := vendorForAgent(c.agent); got != c.want {
			t.Errorf("vendorForAgent(%q) = %q, want %q", c.agent, got, c.want)
		}
	}
}

// TestRequestedModelFromArgs covers both `--model X` and `--model=X` forms,
// the absent case and a trailing `--model` with no value.
func TestRequestedModelFromArgs(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"space form", []string{"--model", "claude-opus-4-8"}, "claude-opus-4-8"},
		{"equals form", []string{"--max-turns", "5", "--model=claude-sonnet-4-5"}, "claude-sonnet-4-5"},
		{"absent", []string{"--max-turns", "5"}, ""},
		{"dangling flag", []string{"--model"}, ""},
		{"nil", nil, ""},
	}
	for _, c := range cases {
		if got := requestedModelFromArgs(c.args); got != c.want {
			t.Errorf("%s: requestedModelFromArgs(%v) = %q, want %q", c.name, c.args, got, c.want)
		}
	}
}

func TestVendorForConfig(t *testing.T) {
	cases := []struct {
		name string
		cfg  *agent.Config
		want string
	}{
		{"nil config", nil, ""},
		{"empty config", &agent.Config{}, ""},
		{"base claude", &agent.Config{Agent: "claude"}, "Anthropic"},
		{"base codex", &agent.Config{Agent: "codex"}, "OpenAI"},
		{"base gemini", &agent.Config{Agent: "gemini"}, "Google"},
		{"openrouter provider", &agent.Config{Agent: "claude", Provider: "openrouter"}, "OpenRouter"},
		{"openrouter case insensitive", &agent.Config{Provider: "OpenRouter"}, "OpenRouter"},
		{"openrouter base url", &agent.Config{Agent: "claude", Env: map[string]string{"ANTHROPIC_BASE_URL": "https://openrouter.ai/api"}}, "OpenRouter"},
		{"openrouter api key in env", &agent.Config{Agent: "claude", Env: map[string]string{"OPENROUTER_API_KEY": "sk-or-test"}}, "OpenRouter"},
		{"custom provider", &agent.Config{Agent: "claude", Provider: "custom"}, "Custom"},
		{"provider only", &agent.Config{Provider: "together"}, "Together"},
		{"provider with multi-byte rune", &agent.Config{Provider: "über"}, "Über"},
		{"unknown agent fallback", &agent.Config{Agent: "mytool"}, "Mytool"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := vendorForConfig(tc.cfg); got != tc.want {
				t.Errorf("vendorForConfig = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRequestedModelFromConfig(t *testing.T) {
	cases := []struct {
		name string
		cfg  *agent.Config
		want string
	}{
		{"nil config", nil, ""},
		{"empty config", &agent.Config{}, ""},
		{"model field", &agent.Config{Model: "qwen/qwen3-coder-next"}, "qwen/qwen3-coder-next"},
		{"prompt args space", &agent.Config{PromptArgs: []string{"--model", "claude-sonnet-4-5"}}, "claude-sonnet-4-5"},
		{"prompt args equals", &agent.Config{PromptArgs: []string{"--model=claude-sonnet-4-5"}}, "claude-sonnet-4-5"},
		{"global args space", &agent.Config{GlobalArgs: []string{"--approve-all", "--model", "opus[1m]"}}, "opus[1m]"},
		{"model field priority over global args", &agent.Config{Model: "qwen", GlobalArgs: []string{"--model", "opus"}}, "qwen"},
		{"model field priority over prompt args", &agent.Config{Model: "qwen", PromptArgs: []string{"--model", "opus"}}, "qwen"},
		{"prompt args priority over global args", &agent.Config{PromptArgs: []string{"--model", "sonnet"}, GlobalArgs: []string{"--model", "opus"}}, "sonnet"},
		{"non-model flags only", &agent.Config{PromptArgs: []string{"--max-turns", "5"}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := requestedModelFromConfig(tc.cfg); got != tc.want {
				t.Errorf("requestedModelFromConfig = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestRunFileAllowsStartFailure asserts start-failure.json passes the
// RunFile allow-list so the SPA can offer a raw download link alongside
// prompt/output/stderr (issue #602).
func TestRunFileAllowsStartFailure(t *testing.T) {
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
		[]byte("---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-in-process\noutputLabel: loop/plan-done\n---\nplan body\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	metaDir := filepath.Join(dataDir, "demo", "issues", "9"+MetaSuffix)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	store := meta.New(metaDir)
	runDir, err := store.CreateRun(now)
	if err != nil {
		t.Fatal(err)
	}
	body := `{"reason":"OOMKilled"}`
	if err := os.WriteFile(filepath.Join(runDir, "start-failure.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	d := NewData(storeFromDir(t, loopDir), dataDir)
	got, err := d.RunFile("demo", 9, runDirName(now), "start-failure.json")
	if err != nil {
		t.Fatalf("RunFile(start-failure.json): %v", err)
	}
	if string(got) != body {
		t.Errorf("RunFile body = %q, want %q", got, body)
	}
}

// TestRunSurfacesPodDiagnostics asserts that RunDetail carries the tail and
// truncation flags for the worker-pod.log and worker-pod-events.txt sidecars
// written by writeWorkerDiagnostics, and that RunFile allow-lists both
// filenames for raw download (issue #671).
func TestRunSurfacesPodDiagnostics(t *testing.T) {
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
		[]byte("---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-in-process\noutputLabel: loop/plan-done\n---\nplan body\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	metaDir := filepath.Join(dataDir, "demo", "issues", "10"+MetaSuffix)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	store := meta.New(metaDir)
	runDir, err := store.CreateRun(now)
	if err != nil {
		t.Fatal(err)
	}
	podLog := "kubelet: Back-off pulling image \"missing/img:1\"\n"
	if err := os.WriteFile(filepath.Join(runDir, "worker-pod.log"), []byte(podLog), 0o644); err != nil {
		t.Fatal(err)
	}
	events := "2026-01-01T00:00:00Z  Warning  Failed  Failed to pull image (x3)\n"
	if err := os.WriteFile(filepath.Join(runDir, "worker-pod-events.txt"), []byte(events), 0o644); err != nil {
		t.Fatal(err)
	}

	d := NewData(storeFromDir(t, loopDir), dataDir)
	rd, err := d.Run("demo", 10, runDirName(now))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !rd.HasPodLog {
		t.Errorf("HasPodLog = false, want true")
	}
	if !rd.HasPodEvents {
		t.Errorf("HasPodEvents = false, want true")
	}
	if rd.PodLogTail != podLog {
		t.Errorf("PodLogTail = %q, want %q", rd.PodLogTail, podLog)
	}
	if rd.PodLogTruncated {
		t.Errorf("PodLogTruncated = true, want false for a short log")
	}
	if rd.PodEventsTail != events {
		t.Errorf("PodEventsTail = %q, want %q", rd.PodEventsTail, events)
	}
	// RunFile must serve both raw files without landing on the fallback 404.
	if b, err := d.RunFile("demo", 10, runDirName(now), "worker-pod.log"); err != nil || string(b) != podLog {
		t.Errorf("RunFile(worker-pod.log) = (%q, %v), want (%q, nil)", b, err, podLog)
	}
	if b, err := d.RunFile("demo", 10, runDirName(now), "worker-pod-events.txt"); err != nil || string(b) != events {
		t.Errorf("RunFile(worker-pod-events.txt) = (%q, %v), want (%q, nil)", b, err, events)
	}
}

// TestRecentIssues drives the cross-loop "last issues" strip (issue #755).
// It seeds two loops with staggered LatestRunStart times and asserts:
//   - the returned rows are sorted by LatestRunStart desc (across loops),
//     with the issue number as a tiebreaker;
//   - the loop name is carried on every row so the SPA can link the row
//     back to the correct issue;
//   - issues without a recorded run are excluded — the strip is meant to
//     show what has moved lately;
//   - the limit clamps the returned length.
func TestRecentIssues(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()

	writeMinimalLoop(t, loopDir, "alpha")
	writeMinimalLoop(t, loopDir, "zeta")

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// Interleave runs so the returned order can only be correct if the sort
	// looks across loops — a naive per-loop concat would keep alpha's newer
	// issue after zeta's fresher one.
	writeIssue(t, dataDir, "alpha", 1, issueFixture{
		prompt:    "plan",
		runStart:  now.Add(-1 * time.Hour),
		runOutput: stopReasonResult("end_turn"),
	})
	writeIssue(t, dataDir, "alpha", 2, issueFixture{
		prompt:    "plan",
		runStart:  now.Add(-5 * time.Hour),
		runOutput: stopReasonResult("end_turn"),
	})
	writeIssue(t, dataDir, "zeta", 3, issueFixture{
		prompt:    "plan",
		runStart:  now.Add(-30 * time.Minute),
		runOutput: stopReasonResult("end_turn"),
	})
	writeIssue(t, dataDir, "zeta", 4, issueFixture{
		prompt:    "plan",
		runStart:  now.Add(-3 * time.Hour),
		runOutput: stopReasonResult("end_turn"),
	})
	// A never-run issue that must be excluded so the strip surfaces only
	// activity — a stub would otherwise pin to the top forever.
	writeIssue(t, dataDir, "alpha", 5, issueFixture{prompt: "plan"})

	d := NewData(storeFromDir(t, loopDir), dataDir)

	rows, err := d.RecentIssues(now, 0)
	if err != nil {
		t.Fatalf("RecentIssues: %v", err)
	}
	// Zero → DefaultRecentIssues (7). Four ran-issue seeds fit under the
	// default, so all four come back.
	wantOrder := []struct {
		loop   string
		number int
	}{
		{"zeta", 3},  // -30m — freshest overall
		{"alpha", 1}, // -1h
		{"zeta", 4},  // -3h
		{"alpha", 2}, // -5h
	}
	if len(rows) != len(wantOrder) {
		t.Fatalf("len(rows) = %d, want %d — rows=%+v", len(rows), len(wantOrder), rows)
	}
	for i, w := range wantOrder {
		if rows[i].Loop != w.loop || rows[i].Number != w.number {
			t.Errorf("rows[%d] = (%q, %d), want (%q, %d)",
				i, rows[i].Loop, rows[i].Number, w.loop, w.number)
		}
	}

	// Every returned row must carry a non-zero LatestRunStart so the SPA
	// can render a timestamp without guessing which field to fall back to.
	for i, r := range rows {
		if r.LatestRunStart.IsZero() {
			t.Errorf("rows[%d].LatestRunStart is zero", i)
		}
	}

	// A limit smaller than the ran-issue count must clamp; the freshest
	// rows win.
	rows2, err := d.RecentIssues(now, 2)
	if err != nil {
		t.Fatalf("RecentIssues(limit=2): %v", err)
	}
	if len(rows2) != 2 {
		t.Fatalf("len(rows2) = %d, want 2", len(rows2))
	}
	if rows2[0].Loop != "zeta" || rows2[0].Number != 3 || rows2[1].Loop != "alpha" || rows2[1].Number != 1 {
		t.Errorf("clamped rows = %+v; want zeta#3 then alpha#1", rows2)
	}
}

// TestRecentIssues_TiebreakOnIssueNumber pins the tiebreak rule when two
// issues share the exact same LatestRunStart: the higher issue number wins,
// matching the loop-view sort order.
func TestRecentIssues_TiebreakOnIssueNumber(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()

	writeMinimalLoop(t, loopDir, "demo")

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	same := now.Add(-1 * time.Hour)
	writeIssue(t, dataDir, "demo", 7, issueFixture{
		prompt:    "plan",
		runStart:  same,
		runOutput: stopReasonResult("end_turn"),
	})
	writeIssue(t, dataDir, "demo", 42, issueFixture{
		prompt:    "plan",
		runStart:  same,
		runOutput: stopReasonResult("end_turn"),
	})

	d := NewData(storeFromDir(t, loopDir), dataDir)
	rows, err := d.RecentIssues(now, 0)
	if err != nil {
		t.Fatalf("RecentIssues: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("len(rows) = %d, want 2", len(rows))
	}
	if rows[0].Number != 42 || rows[1].Number != 7 {
		t.Errorf("tiebreak order = [%d, %d], want [42, 7]", rows[0].Number, rows[1].Number)
	}
}

// TestWaitingForYou pins the three-section split, the section orderings and
// the per-loop counts of the "Waiting for you" view (issue #1037): a
// NeedSupervisor escalation, a code-done issue with an open PR ready to merge,
// two plain human waits, and an agent-owned issue that must be excluded.
func TestWaitingForYou(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()

	writeMinimalLoop(t, loopDir, "alpha")
	writeMinimalLoop(t, loopDir, "zeta")

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// alpha#1 — NeedSupervisor escalation. The label overrides the failed run.
	writeIssue(t, dataDir, "alpha", 1, issueFixture{
		prompt:    "plan",
		runStart:  now.Add(-2 * time.Hour),
		runOutput: `{"jsonrpc":"2.0","id":2,"result":{"stopReason":"error","error":"boom"}}` + "\n",
	})
	// alpha#2 — code done with an open code PR: ready to merge.
	writeIssue(t, dataDir, "alpha", 2, issueFixture{
		prompt:    "plan",
		runStart:  now.Add(-4 * time.Hour),
		runOutput: stopReasonResult("end_turn"),
	})
	setMeta(t, dataDir, "alpha", 2, map[string]string{
		"code-pr-number": "201",
		"code-pr-url":    "https://forge.example/pr/201",
	})
	// alpha#3 — plain human wait, older run than zeta#5 so it sorts last now
	// that WaitingHuman is newest-first (issue #1124).
	writeIssue(t, dataDir, "alpha", 3, issueFixture{
		prompt:    "plan",
		runStart:  now.Add(-5 * time.Hour),
		runOutput: stopReasonResult("end_turn"),
	})
	// alpha#4 — agent still owes the next move (loop/plan label, no run): the
	// view must exclude it.
	writeIssue(t, dataDir, "alpha", 4, issueFixture{prompt: "plan"})
	// zeta#5 — plain human wait, fresher run so it sorts before alpha#3.
	writeIssue(t, dataDir, "zeta", 5, issueFixture{
		prompt:    "plan",
		runStart:  now.Add(-1 * time.Hour),
		runOutput: stopReasonResult("end_turn"),
	})

	d := NewData(storeFromDir(t, loopDir), dataDir)
	// Mirror the label sets the classifier reads: the escalation label on #1,
	// the plan-done breadcrumb on the human waits, and the agent-owned label
	// on #4. #4 must classify as WaitStateAgent and drop out of the view.
	d.IssueMirror = func(loop string, n int, _ bool) IssueMirrorRow {
		switch {
		case loop == "alpha" && n == 1:
			return IssueMirrorRow{Labels: []string{"loop/code", "NeedSupervisor"}, State: "open", OK: true}
		case loop == "alpha" && n == 4:
			return IssueMirrorRow{Labels: []string{"loop/plan"}, State: "open", OK: true}
		default:
			return IssueMirrorRow{Labels: []string{"loop/plan-done"}, State: "open", OK: true}
		}
	}
	// The open code PR on alpha#2 is what promotes it into the PRs-ready
	// section rather than the plain human-wait one.
	d.PRState = func(loop string, prNumber int) (string, bool) {
		if loop == "alpha" && prNumber == 201 {
			return "open", true
		}
		return "", false
	}

	view, err := d.WaitingForYou(now)
	if err != nil {
		t.Fatalf("WaitingForYou: %v", err)
	}

	assertRows := func(section string, rows []WaitingRow, want [][2]any) {
		t.Helper()
		if len(rows) != len(want) {
			t.Fatalf("%s: len = %d, want %d — rows=%+v", section, len(rows), len(want), rows)
		}
		for i, w := range want {
			if rows[i].Loop != w[0] || rows[i].Number != w[1] {
				t.Errorf("%s[%d] = (%q, %d), want (%q, %d)",
					section, i, rows[i].Loop, rows[i].Number, w[0], w[1])
			}
		}
	}

	assertRows("NeedSupervisor", view.NeedSupervisor, [][2]any{{"alpha", 1}})
	if len(view.NeedSupervisor) == 1 && view.NeedSupervisor[0].WaitState != WaitStateSupervisor {
		t.Errorf("NeedSupervisor[0].WaitState = %q, want %q", view.NeedSupervisor[0].WaitState, WaitStateSupervisor)
	}
	assertRows("PRsReady", view.PRsReady, [][2]any{{"alpha", 2}})
	if len(view.PRsReady) == 1 && view.PRsReady[0].CodePRNumber != 201 {
		t.Errorf("PRsReady[0].CodePRNumber = %d, want 201", view.PRsReady[0].CodePRNumber)
	}
	// Newest agent activity first (issue #1124): zeta#5 (-1h) before alpha#3 (-5h).
	assertRows("WaitingHuman", view.WaitingHuman, [][2]any{{"zeta", 5}, {"alpha", 3}})

	if got := view.Counts["alpha"]; got != 3 {
		t.Errorf("Counts[alpha] = %d, want 3", got)
	}
	if got := view.Counts["zeta"]; got != 1 {
		t.Errorf("Counts[zeta] = %d, want 1", got)
	}
	if view.Total != 4 {
		t.Errorf("Total = %d, want 4", view.Total)
	}
}

// TestWaitingForYou_Empty asserts the view is empty (not nil-panicking) when no
// issue is waiting on a human — every issue is agent-owned.
func TestWaitingForYou_Empty(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	writeMinimalLoop(t, loopDir, "solo")
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	writeIssue(t, dataDir, "solo", 1, issueFixture{prompt: "plan"})

	d := NewData(storeFromDir(t, loopDir), dataDir)
	d.IssueMirror = func(string, int, bool) IssueMirrorRow {
		return IssueMirrorRow{Labels: []string{"loop/plan"}, State: "open", OK: true}
	}
	view, err := d.WaitingForYou(now)
	if err != nil {
		t.Fatalf("WaitingForYou: %v", err)
	}
	if len(view.NeedSupervisor)+len(view.PRsReady)+len(view.WaitingHuman) != 0 {
		t.Errorf("expected an empty view, got %+v", view)
	}
	if view.Total != 0 {
		t.Errorf("Total = %d, want 0", view.Total)
	}
}

// TestWaitingForYou_ExcludesNonGreenCodePR pins the CI filter (issue #1064): a
// merge-ready PRsReady row is dropped when its code PR recorded a "failure" or
// "pending" CI verdict — the human cannot merge yet, so the issue is waiting on
// CI, not on a human. A "success" or an empty (unrecorded) status stays
// visible. A NeedSupervisor issue with a red code PR is never filtered: its
// escalation label keeps it in the NeedSupervisor section.
func TestWaitingForYou_ExcludesNonGreenCodePR(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	writeMinimalLoop(t, loopDir, "alpha")
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// Each issue is code-done with an open code PR. The only difference is the
	// recorded CI verdict, so PRsReady inclusion is decided purely by the filter.
	type ciCase struct {
		num      int
		pr       int
		ciStatus string
	}
	cases := []ciCase{
		{num: 1, pr: 101, ciStatus: "failure"}, // excluded
		{num: 2, pr: 102, ciStatus: "pending"}, // excluded
		{num: 3, pr: 103, ciStatus: "success"}, // included
		{num: 4, pr: 104, ciStatus: ""},        // included (unrecorded → green)
		{num: 5, pr: 105, ciStatus: "failure"}, // NeedSupervisor: never filtered
	}
	prOpen := map[int]bool{}
	for i, c := range cases {
		writeIssue(t, dataDir, "alpha", c.num, issueFixture{
			prompt:    "plan",
			runStart:  now.Add(time.Duration(-i-1) * time.Hour),
			runOutput: stopReasonResult("end_turn"),
		})
		meta := map[string]string{
			"code-pr-number": strconv.Itoa(c.pr),
			"code-pr-url":    "https://forge.example/pr/" + strconv.Itoa(c.pr),
		}
		if c.ciStatus != "" {
			meta["code-pr-ci-status"] = c.ciStatus
		}
		setMeta(t, dataDir, "alpha", c.num, meta)
		prOpen[c.pr] = true
	}

	d := NewData(storeFromDir(t, loopDir), dataDir)
	d.IssueMirror = func(_ string, n int, _ bool) IssueMirrorRow {
		if n == 5 {
			return IssueMirrorRow{Labels: []string{"loop/code", "NeedSupervisor"}, State: "open", OK: true}
		}
		return IssueMirrorRow{Labels: []string{"loop/plan-done"}, State: "open", OK: true}
	}
	d.PRState = func(_ string, prNumber int) (string, bool) {
		if prOpen[prNumber] {
			return "open", true
		}
		return "", false
	}

	view, err := d.WaitingForYou(now)
	if err != nil {
		t.Fatalf("WaitingForYou: %v", err)
	}

	prsReady := map[int]bool{}
	for _, r := range view.PRsReady {
		prsReady[r.Number] = true
	}
	if prsReady[1] {
		t.Errorf("PRsReady includes issue 1 (CI failure), want excluded")
	}
	if prsReady[2] {
		t.Errorf("PRsReady includes issue 2 (CI pending), want excluded")
	}
	if !prsReady[3] {
		t.Errorf("PRsReady missing issue 3 (CI success), want included")
	}
	if !prsReady[4] {
		t.Errorf("PRsReady missing issue 4 (CI unrecorded), want included")
	}
	if len(view.PRsReady) != 2 {
		t.Errorf("PRsReady len = %d, want 2 — rows=%+v", len(view.PRsReady), view.PRsReady)
	}

	// The NeedSupervisor carve-out: #5 has a red code PR but its escalation
	// label keeps it visible in the NeedSupervisor section, unfiltered.
	if len(view.NeedSupervisor) != 1 || view.NeedSupervisor[0].Number != 5 {
		t.Errorf("NeedSupervisor = %+v, want just issue 5", view.NeedSupervisor)
	}

	// Counts/Total must reflect only the appended rows: 2 PRsReady + 1
	// NeedSupervisor = 3, with the two red PRs skipped.
	if got := view.Counts["alpha"]; got != 3 {
		t.Errorf("Counts[alpha] = %d, want 3", got)
	}
	if view.Total != 3 {
		t.Errorf("Total = %d, want 3", view.Total)
	}
}

// TestReadIssueSurfacesPlanDefect verifies the display-only "Plan malformed"
// signal (issue #1413): an issue whose plan block was stored broken — leaked
// tool-call markup, or no block at all — reports a reason, while a healthy plan
// and a plan that merely *discusses* the markup report none. Issues that have
// not published a plan yet are ignored, so a fresh `loop/plan` ticket does not
// warn about a block it was never supposed to have.
func TestReadIssueSurfacesPlanDefect(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	bodyUpdatingPlanLoop(t, loopDir, "demo")

	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	for n := range 5 {
		metaDir := filepath.Join(dataDir, "demo", "issues", strconv.Itoa(n+1)+MetaSuffix)
		if err := os.MkdirAll(metaDir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	bodies := map[int]string{
		// 1: the #1405 shape — the whole block is leaked framing.
		1: "<!-- agentloop:plan -->\n<parameter=file_path>x.go</parameter>\n</tool_call>\n<!-- /agentloop:plan -->\n",
		// 2: plan-done with no managed block at all (the second #1413 hole).
		2: "Just the issue text, no plan block.\n",
		// 3: a healthy plan.
		3: "<!-- agentloop:plan -->\n## Plan\n\n1. Do the thing.\n<!-- /agentloop:plan -->\n",
		// 4: a plan that discusses the tokens — must not warn.
		4: "<!-- agentloop:plan -->\n## Plan\n\nReject `</tool_call>` in the output.\n<!-- /agentloop:plan -->\n",
		// 5: not past the plan stage yet, so a missing block is expected.
		5: "No plan yet.\n",
	}
	labelsFor := map[int][]string{
		1: {"loop/plan-done"},
		2: {"loop/plan-done"},
		3: {"loop/plan-done"},
		4: {"loop/plan-done"},
		5: {"loop/plan"},
	}
	d := NewData(storeFromDir(t, loopDir), dataDir)
	d.IssueMirror = func(_ string, n int, _ bool) IssueMirrorRow {
		return IssueMirrorRow{Labels: labelsFor[n], Body: bodies[n], Title: "t", State: "open", OK: true}
	}

	issues, _, err := d.IssuesWindow("demo", 0, 50, now, IssueFilter{})
	if err != nil {
		t.Fatalf("IssuesWindow: %v", err)
	}
	byNum := map[int]IssueView{}
	for _, iv := range issues {
		byNum[iv.Number] = iv
	}
	// The LIST path deliberately leaves this empty: PlanDefect is derived from
	// the body and rendered only by the issue detail page, so parsing every
	// body on every event sweep was pure waste (issue #1452). Pinned so the
	// omission stays deliberate.
	for n := 1; n <= 5; n++ {
		if got := byNum[n].PlanDefect; got != "" {
			t.Errorf("list path computed PlanDefect for issue %d (%q); it is detail-only", n, got)
		}
	}

	// The DETAIL path, which is what the SPA reads, still reports every case.
	detail := func(n int) IssueView {
		det, err := d.Issue("demo", n, now)
		if err != nil {
			t.Fatalf("Issue(%d): %v", n, err)
		}
		return det.IssueView
	}
	if got := detail(1).PlanDefect; !strings.Contains(got, "leaked raw tool-call markup") {
		t.Errorf("issue 1 PlanDefect = %q, want it to name the leak", got)
	}
	if got := detail(2).PlanDefect; got != "no plan block was stored" {
		t.Errorf("issue 2 PlanDefect = %q, want %q", got, "no plan block was stored")
	}
	if got := detail(3).PlanDefect; got != "" {
		t.Errorf("issue 3 (healthy plan) PlanDefect = %q, want empty", got)
	}
	if got := detail(4).PlanDefect; got != "" {
		t.Errorf("issue 4 (plan discussing the markup) PlanDefect = %q, want empty", got)
	}
	if got := detail(5).PlanDefect; got != "" {
		t.Errorf("issue 5 (still at loop/plan) PlanDefect = %q, want empty", got)
	}
}

// TestPlanBlockDefectWithoutMirror pins the no-forge-mirror case: an empty body
// means the mirror has not seen the issue (e.g. `agentloop serve`), not that the
// plan vanished, so nothing is reported. Without this guard every plan-done
// issue would carry a false "no plan block was stored" warning.
func TestPlanBlockDefectWithoutMirror(t *testing.T) {
	repo := &config.Repo{Prompts: []*config.Prompt{{
		Name: "plan", InputLabel: "loop/plan", OutputLabel: "loop/plan-done", UpdateIssueBody: true,
	}}}
	if got := planBlockDefect(repo, []string{"loop/plan-done"}, ""); got != "" {
		t.Errorf("planBlockDefect with no mirrored body = %q, want empty", got)
	}
}
