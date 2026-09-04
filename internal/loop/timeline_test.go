package loop

import (
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/config"
)

// at builds a UTC time at the given offset from the test epoch. Centralising
// the fixture clock keeps the table-driven cases below readable.
func at(minute int) time.Time {
	return time.Date(2026, 6, 26, 12, minute, 0, 0, time.UTC)
}

// tlSets is the default label vocabulary the BuildTimeline cases below run
// against: the standard plan/code steps, with a CI gate on code. The
// classifier reads terminal/CI meaning from here rather than the label
// spelling (#1180).
func tlSets() config.LabelSets {
	return config.NewLabelSets([]*config.Prompt{
		{InputLabel: "loop/plan", InProcessLabel: "loop/plan-in-process", OutputLabel: "loop/plan-done"},
		{InputLabel: "loop/code", InProcessLabel: "loop/code-in-process", OutputLabel: "loop/code-done", CIGateLabel: "loop/code-ci-pending"},
	})
}

func TestBuildTimelinePlanDoneToCode(t *testing.T) {
	events := []Event{
		{Kind: EventLabelAdded, At: at(0), Label: "loop/plan"},
		{Kind: EventRunStart, At: at(1), RunName: "run-1"},
		{Kind: EventRunEnd, At: at(2), RunName: "run-1", Success: true},
		{Kind: EventLabelAdded, At: at(3), Label: "loop/plan-done"},
		{Kind: EventLabelRemoved, At: at(3), Label: "loop/plan"},
		// 30-minute human delay before the operator flips to code.
		{Kind: EventLabelAdded, At: at(33), Label: "loop/code"},
		{Kind: EventLabelRemoved, At: at(33), Label: "loop/plan-done"},
	}
	segs := BuildTimeline(events, at(34), tlSets())

	// Find the segment that starts at the plan-done label addition.
	var planDoneSeg *Segment
	for i := range segs {
		if segs[i].FromEvent.Kind == EventLabelAdded && segs[i].FromEvent.Label == "loop/plan-done" {
			planDoneSeg = &segs[i]
			break
		}
	}
	if planDoneSeg == nil {
		t.Fatalf("expected a segment starting at plan-done, got: %#v", segs)
	}
	if planDoneSeg.Reason != WaitForDecision {
		t.Errorf("plan-done → code reason = %q, want %q", planDoneSeg.Reason, WaitForDecision)
	}
	if got := planDoneSeg.Duration(); got != 30*time.Minute {
		t.Errorf("plan-done → code duration = %s, want 30m", got)
	}
}

func TestBuildTimelineRunOutcomesAndRetry(t *testing.T) {
	events := []Event{
		{Kind: EventLabelAdded, At: at(0), Label: "loop/code"},
		{Kind: EventRunStart, At: at(2), RunName: "run-1"},
		{Kind: EventRunEnd, At: at(5), RunName: "run-1", Success: false},
		// Backoff before the retry.
		{Kind: EventRunStart, At: at(10), RunName: "run-2"},
		{Kind: EventRunEnd, At: at(12), RunName: "run-2", Success: true},
	}
	segs := BuildTimeline(events, time.Time{}, tlSets())

	var sawFailedRun, sawOkRun, sawRetryBackoff, sawDispatchWait bool
	for _, s := range segs {
		switch {
		case s.FromEvent.Kind == EventRunStart && s.ToEvent.Kind == EventRunEnd && !s.ToEvent.Success:
			if s.Reason != AgentRanFailed {
				t.Errorf("run-start → failed run-end reason = %q, want %q", s.Reason, AgentRanFailed)
			}
			sawFailedRun = true
		case s.FromEvent.Kind == EventRunStart && s.ToEvent.Kind == EventRunEnd && s.ToEvent.Success:
			if s.Reason != AgentRanOk {
				t.Errorf("run-start → successful run-end reason = %q, want %q", s.Reason, AgentRanOk)
			}
			sawOkRun = true
		case s.FromEvent.Kind == EventRunEnd && !s.FromEvent.Success && s.ToEvent.Kind == EventRunStart:
			if s.Reason != WaitForAgent {
				t.Errorf("failed-run → retry reason = %q, want %q", s.Reason, WaitForAgent)
			}
			sawRetryBackoff = true
		case s.FromEvent.Kind == EventLabelAdded && s.FromEvent.Label == "loop/code" && s.ToEvent.Kind == EventRunStart:
			if s.Reason != WaitForAgent {
				t.Errorf("code-label → first-run reason = %q, want %q", s.Reason, WaitForAgent)
			}
			sawDispatchWait = true
		}
	}
	if !sawFailedRun {
		t.Errorf("expected an agent-ran-failed segment")
	}
	if !sawOkRun {
		t.Errorf("expected an agent-ran-ok segment")
	}
	if !sawRetryBackoff {
		t.Errorf("expected a retry backoff segment")
	}
	if !sawDispatchWait {
		t.Errorf("expected a dispatch-wait segment")
	}
}

// TestBuildTimelineRateLimitedRunHasDistinctReason guards issue #938: a
// quota-blocked run-end must classify the run's own segment as
// AgentRanRateLimited so retros and dashboards can filter transient quota
// misses out from real crashes without opening each run's output.json.
func TestBuildTimelineRateLimitedRunHasDistinctReason(t *testing.T) {
	events := []Event{
		{Kind: EventLabelAdded, At: at(0), Label: "loop/code"},
		{Kind: EventRunStart, At: at(1), RunName: "run-1"},
		{Kind: EventRunEnd, At: at(2), RunName: "run-1", Success: false, RateLimited: true},
	}
	segs := BuildTimeline(events, time.Time{}, tlSets())

	var runSeg *Segment
	for i := range segs {
		if segs[i].FromEvent.Kind == EventRunStart && segs[i].ToEvent.Kind == EventRunEnd {
			runSeg = &segs[i]
			break
		}
	}
	if runSeg == nil {
		t.Fatalf("expected a run-start → run-end segment, got: %#v", segs)
	}
	if runSeg.Reason != AgentRanRateLimited {
		t.Errorf("rate-limited run reason = %q, want %q", runSeg.Reason, AgentRanRateLimited)
	}
}

func TestBuildTimelineRunStartWithoutEndIsAgentRunning(t *testing.T) {
	// A run-start with no matching run-end is the only shape that should
	// classify as the live "agent-running" chip — a closed historical run
	// must report its outcome instead so the badge does not mislead readers
	// of a finished run (issue #514).
	events := []Event{
		{Kind: EventLabelAdded, At: at(0), Label: "loop/code"},
		{Kind: EventRunStart, At: at(1), RunName: "run-1"},
	}
	segs := BuildTimeline(events, at(8), tlSets())
	if len(segs) == 0 {
		t.Fatalf("expected segments, got none")
	}
	last := segs[len(segs)-1]
	if last.FromEvent.Kind != EventRunStart {
		t.Fatalf("trailing FromEvent.Kind = %s, want %s", last.FromEvent.Kind, EventRunStart)
	}
	if last.Reason != AgentRunning {
		t.Errorf("trailing in-flight reason = %q, want %q", last.Reason, AgentRunning)
	}
}

func TestBuildTimelineCIPending(t *testing.T) {
	events := []Event{
		{Kind: EventLabelAdded, At: at(0), Label: "loop/code"},
		{Kind: EventRunStart, At: at(1), RunName: "run-1"},
		{Kind: EventRunEnd, At: at(5), RunName: "run-1", Success: true},
		// Loop moves the issue into the CI gate immediately after the run.
		{Kind: EventLabelAdded, At: at(5), Label: "loop/code-ci-pending"},
		{Kind: EventLabelRemoved, At: at(5), Label: "loop/code"},
		// CI lands 15 minutes later.
		{Kind: EventLabelAdded, At: at(20), Label: "loop/code-done"},
		{Kind: EventLabelRemoved, At: at(20), Label: "loop/code-ci-pending"},
	}
	segs := BuildTimeline(events, at(25), tlSets())

	var ciSeg *Segment
	for i := range segs {
		// The CI wait segment is the one classified as WaitForCI; same-
		// timestamp groups collapse the headline to the run-end, so the
		// FromEvent.Label is not stable to assert on.
		if segs[i].Reason == WaitForCI {
			ciSeg = &segs[i]
			break
		}
	}
	if ciSeg == nil {
		t.Fatalf("expected a WaitForCI segment, got: %#v", segs)
	}
	if got := ciSeg.Duration(); got != 15*time.Minute {
		t.Errorf("ci-pending duration = %s, want 15m", got)
	}
}

// TestBuildTimelineCIGateLabelAddedAfterRunEnd guards the CI-gate twin of the
// #644 ordering fix: in production the gate label is applied via the forge API
// after the run finishes, so its timestamp is a moment later than the run-end
// (the two come from independent clocks). The trailing segment then opens on
// the gate-label add, not the run-end, and must still classify as WaitForCI —
// otherwise a gate-parked issue reads "waiting for agent" in the body chip
// while the web-ui column shows it waiting on CI. TestBuildTimelineCIPending
// above only exercises the same-timestamp grouping, which masks this path.
func TestBuildTimelineCIGateLabelAddedAfterRunEnd(t *testing.T) {
	events := []Event{
		{Kind: EventLabelAdded, At: at(0), Label: "loop/code"},
		{Kind: EventRunStart, At: at(1), RunName: "run-1"},
		{Kind: EventRunEnd, At: at(3), RunName: "run-1", Success: true},
		// Gate label recorded 2s later, on the forge's clock — its own transition.
		{Kind: EventLabelAdded, At: at(3).Add(2 * time.Second), Label: "loop/code-ci-pending"},
		{Kind: EventLabelRemoved, At: at(3).Add(2 * time.Second), Label: "loop/code"},
	}
	segs := BuildTimeline(events, at(20), tlSets())
	if len(segs) == 0 {
		t.Fatalf("expected segments, got none")
	}
	last := segs[len(segs)-1]
	if last.FromEvent.Kind != EventLabelAdded || last.FromEvent.Label != "loop/code-ci-pending" {
		t.Fatalf("trailing FromEvent = %s/%q, want label-added loop/code-ci-pending (test would not exercise the bug)", last.FromEvent.Kind, last.FromEvent.Label)
	}
	if last.Reason != WaitForCI {
		t.Errorf("trailing reason on a gate-parked issue = %q, want %q", last.Reason, WaitForCI)
	}
}

func TestBuildTimelineCodeDoneToClosed(t *testing.T) {
	events := []Event{
		{Kind: EventLabelAdded, At: at(0), Label: "loop/code-done"},
		{Kind: EventIssueClosed, At: at(10)},
	}
	segs := BuildTimeline(events, time.Time{}, tlSets())
	if len(segs) != 1 {
		t.Fatalf("expected 1 segment, got %d: %#v", len(segs), segs)
	}
	if segs[0].Reason != WaitForDecision {
		t.Errorf("code-done → closed reason = %q, want %q", segs[0].Reason, WaitForDecision)
	}
}

func TestBuildTimelineOpenIssueTrailingSegment(t *testing.T) {
	events := []Event{
		{Kind: EventLabelAdded, At: at(0), Label: "loop/code"},
		{Kind: EventRunStart, At: at(1), RunName: "run-1"},
		{Kind: EventRunEnd, At: at(3), RunName: "run-1", Success: false},
	}
	// now = at(8) creates a 5-minute trailing segment from the failed run
	// to the (synthetic) issue-closed terminator.
	segs := BuildTimeline(events, at(8), tlSets())
	if len(segs) == 0 {
		t.Fatalf("expected segments, got none")
	}
	last := segs[len(segs)-1]
	if got := last.To; !got.Equal(at(8)) {
		t.Errorf("trailing segment end = %s, want %s", got, at(8))
	}
	if last.Reason != WaitForAgent {
		t.Errorf("trailing-segment reason = %q, want %q", last.Reason, WaitForAgent)
	}
}

func TestBuildTimelineTrailingSegmentSuppressedWithZeroNow(t *testing.T) {
	events := []Event{
		{Kind: EventLabelAdded, At: at(0), Label: "loop/code"},
		{Kind: EventRunStart, At: at(1), RunName: "run-1"},
	}
	segs := BuildTimeline(events, time.Time{}, tlSets())
	if len(segs) != 1 {
		t.Fatalf("expected exactly the inter-event segment, got %d: %#v", len(segs), segs)
	}
	// The single segment closes at the run-start, not at "now".
	if got := segs[0].To; !got.Equal(at(1)) {
		t.Errorf("segment end = %s, want %s", got, at(1))
	}
}

func TestBuildTimelineEmpty(t *testing.T) {
	if got := BuildTimeline(nil, at(0), tlSets()); got != nil {
		t.Errorf("empty events should produce nil segments, got %#v", got)
	}
}

func TestBuildTimelineCollapsesSameTimestampGroup(t *testing.T) {
	// Events sharing a timestamp form one transition, never zero-duration
	// segments. The headline event picked for that transition is the most
	// concrete: a run-start here outranks a label change.
	events := []Event{
		{Kind: EventRunStart, At: at(0), RunName: "run-1"},
		{Kind: EventLabelAdded, At: at(0), Label: "loop/code"},
	}
	segs := BuildTimeline(events, at(5), tlSets())
	if len(segs) != 1 {
		t.Fatalf("expected 1 segment, got %d: %#v", len(segs), segs)
	}
	if segs[0].FromEvent.Kind != EventRunStart {
		t.Errorf("headline FromEvent.Kind = %s, want %s", segs[0].FromEvent.Kind, EventRunStart)
	}
}

// TestBuildTimelineTrailingSegmentAfterPlanDoneRunEnd reproduces issue #644.
// In real dispatch the loop records the plan output label a moment before the
// run-end, so the trailing segment ends up with prev=EventRunEnd and the
// classifier's EventLabelAdded plan-done branch never fires. The trailing chip
// must still read "waiting for human" because loop/plan-done is active.
func TestBuildTimelineTrailingSegmentAfterPlanDoneRunEnd(t *testing.T) {
	events := []Event{
		{Kind: EventLabelAdded, At: at(0), Label: "loop/plan"},
		{Kind: EventLabelRemoved, At: at(1), Label: "loop/plan"},
		{Kind: EventLabelAdded, At: at(1), Label: "loop/plan-in-process"},
		{Kind: EventRunStart, At: at(1).Add(time.Second), RunName: "run-1"},
		{Kind: EventLabelAdded, At: at(3), Label: "loop/plan-done"},
		{Kind: EventLabelRemoved, At: at(3), Label: "loop/plan-in-process"},
		{Kind: EventRunEnd, At: at(3).Add(time.Millisecond), RunName: "run-1", Success: true},
	}
	segs := BuildTimeline(events, at(10), tlSets())
	if len(segs) == 0 {
		t.Fatalf("expected segments, got none")
	}
	last := segs[len(segs)-1]
	if last.FromEvent.Kind != EventRunEnd {
		t.Fatalf("trailing FromEvent.Kind = %s, want %s (test would not exercise the bug)", last.FromEvent.Kind, EventRunEnd)
	}
	if last.Reason != WaitForDecision {
		t.Errorf("trailing reason after plan-done run-end = %q, want %q", last.Reason, WaitForDecision)
	}
}

// TestBuildTimelineTrailingSegmentAfterCodeDoneRunEnd is the code-done twin
// of the plan-done regression above.
func TestBuildTimelineTrailingSegmentAfterCodeDoneRunEnd(t *testing.T) {
	events := []Event{
		{Kind: EventLabelAdded, At: at(0), Label: "loop/code"},
		{Kind: EventLabelRemoved, At: at(1), Label: "loop/code"},
		{Kind: EventLabelAdded, At: at(1), Label: "loop/code-in-process"},
		{Kind: EventRunStart, At: at(1).Add(time.Second), RunName: "run-1"},
		{Kind: EventLabelAdded, At: at(3), Label: "loop/code-done"},
		{Kind: EventLabelRemoved, At: at(3), Label: "loop/code-in-process"},
		{Kind: EventRunEnd, At: at(3).Add(time.Millisecond), RunName: "run-1", Success: true},
	}
	segs := BuildTimeline(events, at(10), tlSets())
	if len(segs) == 0 {
		t.Fatalf("expected segments, got none")
	}
	last := segs[len(segs)-1]
	if last.FromEvent.Kind != EventRunEnd {
		t.Fatalf("trailing FromEvent.Kind = %s, want %s (test would not exercise the bug)", last.FromEvent.Kind, EventRunEnd)
	}
	if last.Reason != WaitForDecision {
		t.Errorf("trailing reason after code-done run-end = %q, want %q", last.Reason, WaitForDecision)
	}
}

// TestBuildTimelineTrailingSegmentAfterFailedRunStillAgent guards against
// mis-classifying a failed trailing run-end as waiting-for-human when a
// -done label happens to be active (which it shouldn't be, but paranoia is
// cheap): the "success" gate on the new branch must hold.
func TestBuildTimelineTrailingSegmentAfterFailedRunStillAgent(t *testing.T) {
	events := []Event{
		{Kind: EventLabelAdded, At: at(0), Label: "loop/code"},
		{Kind: EventRunStart, At: at(1), RunName: "run-1"},
		{Kind: EventRunEnd, At: at(3), RunName: "run-1", Success: false},
	}
	segs := BuildTimeline(events, at(8), tlSets())
	if len(segs) == 0 {
		t.Fatalf("expected segments, got none")
	}
	last := segs[len(segs)-1]
	if last.Reason != WaitForAgent {
		t.Errorf("trailing reason after failed run-end = %q, want %q", last.Reason, WaitForAgent)
	}
}

// TestBuildTimelineNeedSupervisorIsHumanWait reproduces issue #704: after the
// run retries are exhausted and the issue is escalated to NeedSupervisor, the
// scheduler skips the issue until a human clears the label, so the trailing
// gap is a human wait — not the WaitForAgent default that mislabelled the
// top-of-issue "Current state:" chip as "waiting for agent".
func TestBuildTimelineNeedSupervisorIsHumanWait(t *testing.T) {
	events := []Event{
		{Kind: EventLabelAdded, At: at(0), Label: "loop/code"},
		{Kind: EventRunStart, At: at(1), RunName: "run-1"},
		{Kind: EventRunEnd, At: at(3), RunName: "run-1", Success: false},
		{Kind: EventLabelAdded, At: at(4), Label: SupervisorLabel},
	}
	segs := BuildTimeline(events, at(9), tlSets())
	if len(segs) == 0 {
		t.Fatalf("expected segments, got none")
	}
	last := segs[len(segs)-1]
	if last.Reason != WaitForDecision {
		t.Errorf("trailing reason after NeedSupervisor = %q, want %q", last.Reason, WaitForDecision)
	}
}

// TestBuildTimelineNeedSupervisorDominatesCIGate ensures a NeedSupervisor'd
// issue that also still carries a ci-pending label reports the human wait, not
// the CI gate — the human has to clear NeedSupervisor before anything moves.
func TestBuildTimelineNeedSupervisorDominatesCIGate(t *testing.T) {
	events := []Event{
		{Kind: EventLabelAdded, At: at(0), Label: "loop/code"},
		{Kind: EventLabelAdded, At: at(1), Label: "loop/code-ci-pending"},
		{Kind: EventRunStart, At: at(2), RunName: "run-1"},
		{Kind: EventRunEnd, At: at(3), RunName: "run-1", Success: true},
		{Kind: EventLabelAdded, At: at(4), Label: SupervisorLabel},
	}
	segs := BuildTimeline(events, at(9), tlSets())
	last := segs[len(segs)-1]
	if last.Reason != WaitForDecision {
		t.Errorf("trailing reason with NeedSupervisor + ci-pending = %q, want %q", last.Reason, WaitForDecision)
	}
}

// TestBuildTimelineCustomStepOutputLabelIsHumanWait is the #1180 regression
// guard: a custom step whose output label follows neither the "plan" nor the
// "code" naming (loop/repo-check-done) must still classify its trailing
// segment as WaitForDecision, matching the "waiting for human" column the
// web-ui's ClassifyWait already reports. Before the fix the spelling-based
// heuristic missed it and the top-of-issue chip read "waiting for agent".
func TestBuildTimelineCustomStepOutputLabelIsHumanWait(t *testing.T) {
	sets := config.NewLabelSets([]*config.Prompt{
		{InputLabel: "loop/repo-check", InProcessLabel: "loop/repo-check-in-process", OutputLabel: "loop/repo-check-done"},
	})
	events := []Event{
		{Kind: EventLabelAdded, At: at(0), Label: "loop/repo-check"},
		{Kind: EventLabelRemoved, At: at(1), Label: "loop/repo-check"},
		{Kind: EventLabelAdded, At: at(1), Label: "loop/repo-check-in-process"},
		{Kind: EventRunStart, At: at(1).Add(time.Second), RunName: "run-1"},
		{Kind: EventRunEnd, At: at(3), RunName: "run-1", Success: true},
		{Kind: EventLabelAdded, At: at(4), Label: "loop/repo-check-done"},
		{Kind: EventLabelRemoved, At: at(4), Label: "loop/repo-check-in-process"},
	}
	segs := BuildTimeline(events, at(20), sets)
	if len(segs) == 0 {
		t.Fatalf("expected segments, got none")
	}
	last := segs[len(segs)-1]
	if last.Reason != WaitForDecision {
		t.Errorf("trailing reason on loop/repo-check-done = %q, want %q", last.Reason, WaitForDecision)
	}
}

// TestBuildTimelineUnknownDoneLabelWithoutConfigIsAgentWait pins the other
// half of the config-driven contract: a "-done"-looking label the loop does
// NOT declare as an output label is not treated as terminal — the classifier
// trusts the configured vocabulary, not the spelling.
func TestBuildTimelineUnknownDoneLabelWithoutConfigIsAgentWait(t *testing.T) {
	// tlSets() knows only plan/code; loop/mystery-done is not configured.
	events := []Event{
		{Kind: EventLabelAdded, At: at(0), Label: "loop/mystery-done"},
	}
	segs := BuildTimeline(events, at(9), tlSets())
	if len(segs) == 0 {
		t.Fatalf("expected segments, got none")
	}
	if last := segs[len(segs)-1]; last.Reason != WaitForAgent {
		t.Errorf("trailing reason on an unconfigured -done label = %q, want %q", last.Reason, WaitForAgent)
	}
}
