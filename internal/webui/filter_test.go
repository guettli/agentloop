package webui

import (
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
)

// TestClassifyWait pins the loop-view chip → filter chip vocabulary mapping
// from data.go's classify() into ClassifyWait's coarser six-bucket form. The
// frontend renders off this same vocabulary so the chip on a row and the
// filter chip that selects it must always agree.
func TestClassifyWait(t *testing.T) {
	// planAgentLabels stands in for the union of InputLabel + InProcessLabel
	// across the loop's prompts — the map ClassifyWait consults to decide
	// whether the loop still owes the next move.
	planAgentLabels := map[string]bool{
		"loop/plan":            true,
		"loop/plan-in-process": true,
	}
	cases := []struct {
		name        string
		iv          IssueView
		ciGateLabel string
		agentLabels map[string]bool
		want        WaitState
	}{
		{
			name: "live lock dominates everything",
			iv:   IssueView{HasLock: true, LockLive: true, Result: &agent.Result{Success: true}},
			want: WaitStateRunning,
		},
		{
			name: "stale lock surfaces even with a successful prior run",
			iv:   IssueView{HasLock: true, LockLive: false, Result: &agent.Result{Success: true}},
			want: WaitStateStale,
		},
		{
			name: "no runs yet falls into waiting-for-agent",
			iv:   IssueView{},
			want: WaitStateAgent,
		},
		{
			// Issue #949: an open issue whose mirrored label set carries no
			// loop/* label is not waiting for an agent — agentloop won't
			// process it until a human classifies it. Previously the
			// "Result == nil" fallback below bucketed these rows as
			// WaitStateAgent, which read as "waiting for agent" on the loop
			// view.
			name: "open issue with no loop/* label classifies as nolabel (issue #949)",
			iv:   IssueView{Labels: []string{"area/infra"}},
			want: WaitStateNoLabel,
		},
		{
			// Issue #949: the check is gated on Labels != nil so a mirror
			// that has not synced yet (e.g. `agentloop serve` or a cold
			// pod) keeps the pre-fix WaitStateAgent behaviour rather than
			// tarring every row as "no label".
			name: "no runs yet with nil labels stays waiting-for-agent (mirror not wired)",
			iv:   IssueView{Labels: nil},
			want: WaitStateAgent,
		},
		{
			// Issue #949: a loop/* label present with no result still
			// classifies as WaitStateAgent — the loop is genuinely about
			// to pick this issue up.
			name: "loop/* label with no result still classifies as agent",
			iv:   IssueView{Labels: []string{"loop/plan"}},
			want: WaitStateAgent,
		},
		{
			// Issue #949: closed wins over the no-label check — a closed
			// issue is terminal regardless of its label set.
			name: "closed dominates the no-label bucket (issue #949)",
			iv:   IssueView{Closed: true, Labels: []string{"area/infra"}},
			want: WaitStateClosed,
		},
		{
			// Issue #949: a live lock wins over the no-label check — an
			// agent is provably running against the issue, so the missing
			// loop/* label is not the story.
			name: "live lock dominates the no-label bucket (issue #949)",
			iv:   IssueView{HasLock: true, LockLive: true, Labels: []string{"area/infra"}},
			want: WaitStateRunning,
		},
		{
			name:        "success with CI gate and live session is waiting on CI",
			iv:          IssueView{HasSession: true, Result: &agent.Result{Success: true}},
			ciGateLabel: "loop/code-ci-pending",
			want:        WaitStateCI,
		},
		{
			name: "success without a CI gate is waiting on a human",
			iv:   IssueView{HasSession: true, Result: &agent.Result{Success: true}},
			want: WaitStateHuman,
		},
		{
			name:        "success with CI gate but cleared session is waiting on a human",
			iv:          IssueView{HasSession: false, Result: &agent.Result{Success: true}},
			ciGateLabel: "loop/code-ci-pending",
			want:        WaitStateHuman,
		},
		{
			name: "failure surfaces as failed",
			iv:   IssueView{Result: &agent.Result{ErrorMessage: "boom"}},
			want: WaitStateFailed,
		},
		{
			name: "crashed run surfaces as failed",
			iv:   IssueView{Result: &agent.Result{Crashed: true}},
			want: WaitStateFailed,
		},
		{
			name: "closed dominates a no-run issue (issue #763)",
			iv:   IssueView{Closed: true},
			want: WaitStateClosed,
		},
		{
			name: "closed dominates a live lock — nothing to wait on once it's done",
			iv:   IssueView{Closed: true, HasLock: true, LockLive: true, Result: &agent.Result{Success: true}},
			want: WaitStateClosed,
		},
		{
			name: "closed dominates a prior failure — issue is terminated regardless",
			iv:   IssueView{Closed: true, Result: &agent.Result{ErrorMessage: "boom"}},
			want: WaitStateClosed,
		},
		{
			// Regression pin for issue #910: the loop set the InProcessLabel
			// again after a prior successful run (manual restart, feedback
			// resume, or the InProcessLabel/lock-file race), so the stale
			// success on disk must not read as "waiting for human".
			name:        "in-process label with successful prior run classifies as agent",
			iv:          IssueView{Labels: []string{"loop/plan-in-process"}, Result: &agent.Result{Success: true}},
			agentLabels: planAgentLabels,
			want:        WaitStateAgent,
		},
		{
			// The user (or scheduler) put InputLabel back on to re-trigger the
			// stage after a successful earlier run.
			name:        "input label after successful prior run classifies as agent",
			iv:          IssueView{Labels: []string{"loop/plan"}, Result: &agent.Result{Success: true}},
			agentLabels: planAgentLabels,
			want:        WaitStateAgent,
		},
		{
			// Only Input/InProcess trip the override — OutputLabel means the
			// run really is done and the human owes the review.
			name:        "output label with successful prior run stays human",
			iv:          IssueView{Labels: []string{"loop/plan-done"}, Result: &agent.Result{Success: true}},
			agentLabels: planAgentLabels,
			want:        WaitStateHuman,
		},
		{
			// Pins the plan-done vs plan-questions split introduced in
			// commit 16e6b35: QuestionsLabel is still human-owed.
			name:        "questions label stays human",
			iv:          IssueView{Labels: []string{"loop/plan-questions"}, Result: &agent.Result{Success: true}},
			agentLabels: planAgentLabels,
			want:        WaitStateHuman,
		},
		{
			// The live lock check runs before the label loop, so an agent
			// mid-run is still WaitStateRunning even though the label matches.
			name:        "live lock still dominates the in-process label",
			iv:          IssueView{HasLock: true, LockLive: true, Labels: []string{"loop/plan-in-process"}, Result: &agent.Result{Success: true}},
			agentLabels: planAgentLabels,
			want:        WaitStateRunning,
		},
		{
			// Closed is terminal and dominates every other signal — a stray
			// in-process label on a merged ticket must not resurrect it.
			name:        "closed still dominates the in-process label",
			iv:          IssueView{Closed: true, Labels: []string{"loop/plan-in-process"}, Result: &agent.Result{Success: true}},
			agentLabels: planAgentLabels,
			want:        WaitStateClosed,
		},
		{
			// Issue #1037: NeedSupervisor overrides the run outcome. Without the
			// escalation branch this failed run would read as WaitStateFailed.
			name: "NeedSupervisor label overrides a failed run",
			iv:   IssueView{Labels: []string{"loop/code", "NeedSupervisor"}, Result: &agent.Result{ErrorMessage: "boom"}},
			want: WaitStateSupervisor,
		},
		{
			// Issue #1037: NeedSupervisor overrides the agent-owned breadcrumb
			// label the escalated issue still carries — otherwise it would read
			// as WaitStateAgent as if a dispatch were imminent.
			name:        "NeedSupervisor label overrides the agent-owned breadcrumb",
			iv:          IssueView{Labels: []string{"loop/plan", "NeedSupervisor"}, Result: &agent.Result{Success: true}},
			agentLabels: planAgentLabels,
			want:        WaitStateSupervisor,
		},
		{
			// A live lock still wins — an agent is provably running.
			name: "live lock dominates the NeedSupervisor label",
			iv:   IssueView{HasLock: true, LockLive: true, Labels: []string{"NeedSupervisor"}},
			want: WaitStateRunning,
		},
		{
			// Closed is terminal — a supervisor escalation on a retired ticket
			// is not something anyone is waiting on.
			name: "closed dominates the NeedSupervisor label",
			iv:   IssueView{Closed: true, Labels: []string{"NeedSupervisor"}},
			want: WaitStateClosed,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ClassifyWait(c.iv, c.ciGateLabel, c.agentLabels); got != c.want {
				t.Errorf("ClassifyWait = %q, want %q", got, c.want)
			}
		})
	}
}

// TestParseWaitState asserts the parser accepts every documented enum value
// and rejects anything else, since the API handler relies on it to reject
// bad ?wait= values with 400 instead of silently dropping them.
func TestParseWaitState(t *testing.T) {
	for _, s := range []string{"running", "stale", "ci", "human", "supervisor", "agent", "failed", "closed", "nolabel"} {
		if _, ok := ParseWaitState(s); !ok {
			t.Errorf("ParseWaitState(%q) = false, want true", s)
		}
	}
	for _, s := range []string{"", "RUNNING", "unknown", "waiting-for-human"} {
		if _, ok := ParseWaitState(s); ok {
			t.Errorf("ParseWaitState(%q) = true, want false", s)
		}
	}
}

// TestIssueFilterMatches walks one IssueFilter predicate per case and asserts
// both the positive and negative answer, so a future refactor cannot silently
// turn a filter into a no-op (or vice versa). The fixture issue is constructed
// so every predicate has a distinct on/off state to flip.
func TestIssueFilterMatches(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	iv := IssueView{
		Number: 42,
		Prompt: "plan",
		Title:  "Investigate flaky upload",
		// A loop/* label keeps the fixture on the WaitStateHuman side of the
		// no-label branch added in issue #949 so the wait-bucket predicate
		// under test still exercises the human bucket.
		Labels:         []string{"area/infra", "Urgent", "loop/plan-done"},
		HasLatestRun:   true,
		LatestRunStart: now.Add(-2 * time.Hour),
		Result:         &agent.Result{Success: true},
		PlanPRNumber:   17,
	}
	cases := []struct {
		name   string
		filter IssueFilter
		want   bool
	}{
		{"zero filter matches everything", IssueFilter{}, true},

		{"q matches title fragment", IssueFilter{Query: "flaky"}, true},
		{"q matches case-insensitively", IssueFilter{Query: "FLAKY"}, true},
		{"q matches issue number", IssueFilter{Query: "42"}, true},
		{"q matches prompt name", IssueFilter{Query: "plan"}, true},
		{"q misses unrelated text", IssueFilter{Query: "rocket"}, false},

		{"wait matches the bucket", IssueFilter{Waits: []WaitState{WaitStateHuman}}, true},
		{"wait OR includes the bucket", IssueFilter{Waits: []WaitState{WaitStateFailed, WaitStateHuman}}, true},
		{"wait excludes a different bucket", IssueFilter{Waits: []WaitState{WaitStateFailed}}, false},

		{"label AND-match passes when every label is present", IssueFilter{Labels: []string{"area/infra", "Urgent"}}, true},
		{"label AND-match fails when one label is missing", IssueFilter{Labels: []string{"area/infra", "blocked"}}, false},

		{"hasPR true matches an issue with a plan PR", IssueFilter{HasPR: boolPtr(true)}, true},
		{"hasPR false rejects an issue with a plan PR", IssueFilter{HasPR: boolPtr(false)}, false},

		{"ageMin matches a run older than the threshold", IssueFilter{AgeMin: 30 * time.Minute}, true},
		{"ageMin rejects a run younger than the threshold", IssueFilter{AgeMin: 12 * time.Hour}, false},
		{"ageMax matches a run younger than the threshold", IssueFilter{AgeMax: 24 * time.Hour}, true},
		{"ageMax rejects a run older than the threshold", IssueFilter{AgeMax: 30 * time.Minute}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.filter.matches(iv, "", nil, now); got != c.want {
				t.Errorf("matches = %v, want %v", got, c.want)
			}
		})
	}
}

// TestIssueFilterMatchesAgeRequiresRun guards the rule that age predicates
// exclude issues without a recorded run — otherwise a brand-new issue with no
// run would silently slip past an "older than 7 days" filter as zero age.
func TestIssueFilterMatchesAgeRequiresRun(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	iv := IssueView{Number: 99}
	if (IssueFilter{AgeMin: time.Hour}).matches(iv, "", nil, now) {
		t.Errorf("AgeMin matched an issue with no recorded run")
	}
	if (IssueFilter{AgeMax: time.Hour}).matches(iv, "", nil, now) {
		t.Errorf("AgeMax matched an issue with no recorded run")
	}
}

// TestIssueFilterWaitUsesCIGateLabel pins the rule that the wait filter sees
// the same CI-gate awareness the dashboard summary uses — without the gate
// label a parked-on-CI issue would be misclassified as "waiting on a human"
// and a CI-bucket filter would silently drop it.
func TestIssueFilterWaitUsesCIGateLabel(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	iv := IssueView{
		Prompt:     "code",
		HasSession: true,
		Result:     &agent.Result{Success: true},
	}
	f := IssueFilter{Waits: []WaitState{WaitStateCI}}
	if !f.matches(iv, "loop/code-ci-pending", nil, now) {
		t.Errorf("ci-bucket filter did not match a parked-on-CI issue")
	}
	if f.matches(iv, "", nil, now) {
		t.Errorf("ci-bucket filter matched without a gate label — should bucket as human")
	}
}

// TestIssueFilterWaitUsesAgentLabels pins issue #910: an issue carrying an
// InputLabel or InProcessLabel alongside a stale successful Result must be
// classified as WaitStateAgent (the loop still owes the next move), not as
// WaitStateHuman. Without the label-aware branch the ?wait=agent chip would
// silently drop these rows and ?wait=human would over-report.
func TestIssueFilterWaitUsesAgentLabels(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	iv := IssueView{
		Prompt:         "plan",
		Labels:         []string{"loop/plan-in-process"},
		HasLatestRun:   true,
		LatestRunStart: now.Add(-2 * time.Hour),
		Result:         &agent.Result{Success: true},
	}
	agentLabels := map[string]bool{
		"loop/plan":            true,
		"loop/plan-in-process": true,
	}
	if !(IssueFilter{Waits: []WaitState{WaitStateAgent}}).matches(iv, "", agentLabels, now) {
		t.Errorf("wait=agent dropped an in-process-labelled issue — loop still owes the next move")
	}
	if (IssueFilter{Waits: []WaitState{WaitStateHuman}}).matches(iv, "", agentLabels, now) {
		t.Errorf("wait=human matched an in-process-labelled issue — the stale successful Result must not read as human-owed")
	}
}

// TestIssueFilterHidesClosedByDefault pins issue #895: the loop view is a
// "who's waiting" list, so a closed issue must not surface unless the caller
// explicitly opts in via WaitStateClosed. Every branch below is a
// representative closed IssueView shape so a regression in ClassifyWait's
// closed short-circuit or the matches() opt-in gate surfaces here.
func TestIssueFilterHidesClosedByDefault(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	closedIV := IssueView{
		Number:         254,
		Title:          "Investigate flaky upload",
		HasLatestRun:   true,
		LatestRunStart: now.Add(-2 * time.Hour),
		Result:         &agent.Result{Success: true},
		Closed:         true,
	}
	openIV := IssueView{
		Number:         255,
		Title:          "Investigate flaky upload",
		HasLatestRun:   true,
		LatestRunStart: now.Add(-2 * time.Hour),
		Result:         &agent.Result{Success: true},
	}
	if (IssueFilter{}).matches(closedIV, "", nil, now) {
		t.Errorf("zero filter matched a closed issue — closed must be opt-in (issue #895)")
	}
	if !(IssueFilter{}).matches(openIV, "", nil, now) {
		t.Errorf("zero filter dropped an open issue — only closed should be excluded")
	}
	// Non-closed filter (any other wait bucket) also drops closed issues.
	if (IssueFilter{Waits: []WaitState{WaitStateHuman}}).matches(closedIV, "", nil, now) {
		t.Errorf("wait=human matched a closed issue — the exclusion applies before the wait check")
	}
	// Explicit opt-in: passing WaitStateClosed lets closed issues through.
	if !(IssueFilter{Waits: []WaitState{WaitStateClosed}}).matches(closedIV, "", nil, now) {
		t.Errorf("wait=closed dropped a closed issue — opt-in must work")
	}
	// Mixed opt-in: wait=[human,closed] returns both the open (human) issue
	// and closed issues (the union), not neither.
	f := IssueFilter{Waits: []WaitState{WaitStateHuman, WaitStateClosed}}
	if !f.matches(closedIV, "", nil, now) {
		t.Errorf("wait=[human,closed] dropped the closed issue")
	}
	if !f.matches(openIV, "", nil, now) {
		t.Errorf("wait=[human,closed] dropped the open (human) issue")
	}
}

// TestIssueFilterShowsNoLabelByDefault pins issue #949: an open issue with no
// loop/* label is still surfaced by the loop view by default (unlike closed
// issues, which are opt-in). A human still has to act — classify the issue
// with a loop/* label — so hiding these rows would leave newly reported
// issues invisible on the "who's waiting" list.
func TestIssueFilterShowsNoLabelByDefault(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	iv := IssueView{
		Number: 949,
		Title:  "Investigate flaky upload",
		Labels: []string{"area/infra"},
	}
	if !(IssueFilter{}).matches(iv, "", nil, now) {
		t.Errorf("zero filter dropped an unlabelled open issue — nolabel must be visible by default")
	}
	if !(IssueFilter{Waits: []WaitState{WaitStateNoLabel}}).matches(iv, "", nil, now) {
		t.Errorf("wait=nolabel dropped an unlabelled open issue — opt-in filter must match")
	}
	if (IssueFilter{Waits: []WaitState{WaitStateAgent}}).matches(iv, "", nil, now) {
		t.Errorf("wait=agent matched an unlabelled open issue — bucket must be exclusive of nolabel")
	}
}

func boolPtr(b bool) *bool { return &b }
