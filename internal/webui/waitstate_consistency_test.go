package webui

import (
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/loop"
)

// TestWaitStateClassifiersAgree is the standing invariant behind the #1180
// fix: for the "who makes the next move" partition — agent vs. human — the
// loop-view column (webui.ClassifyWait) and the issue-body chip (internal/loop's
// timeline classifier, via renderWaitStateNote) must reach the same verdict for
// a parked issue.
//
// Before the fix the two disagreed for any step the loop's timeline classifier
// did not recognise by spelling: a custom step (loop/repo-check-done) or a
// renamed output label (loop/code-finished) read as "waiting for human" in the
// column yet "waiting for agent" in the body. Both now derive their meaning
// from config.LabelSets, so this test sweeps a config that deliberately
// includes those shapes and asserts the two classifiers land on the same
// bucket for every prompt's terminal output label and for a live input label.
//
// Scope: this reconciles only the human/agent next-move partition, which is the
// #1180 bug class. It deliberately does NOT assert parity for two column buckets
// that have no live-wait equivalent in the timeline's WaitReason vocabulary and
// are surfaced by ClassifyWait purely to draw operator attention:
//   - WaitStateFailed: after a failed run the loop will retry, so the timeline's
//     trailing gap is legitimately WaitForAgent while the column flags "failed".
//   - WaitStateSupervisor: the timeline collapses it into WaitForDecision (both
//     agree a human must act); the column keeps a distinct "needs supervisor"
//     badge.
//
// The CI-gate path (WaitForCI / WaitStateCI) is covered at the timeline level by
// TestBuildTimelineCIGateLabelAddedAfterRunEnd; it is not cross-checked here
// because ClassifyWait keys WaitStateCI on live-session state that the timeline
// event stream does not carry.
func TestWaitStateClassifiersAgree(t *testing.T) {
	prompts := []*config.Prompt{
		{Name: "plan", InputLabel: "loop/plan", InProcessLabel: "loop/plan-in-process", OutputLabel: "loop/plan-done"},
		{Name: "code", InputLabel: "loop/code", InProcessLabel: "loop/code-in-process", OutputLabel: "loop/code-done", CIGateLabel: "loop/code-ci-pending"},
		{Name: "repo-check", InputLabel: "loop/repo-check", InProcessLabel: "loop/repo-check-in-process", OutputLabel: "loop/repo-check-done"},
		{Name: "review", InputLabel: "loop/review", InProcessLabel: "loop/review-in-process", OutputLabel: "loop/review-finished"},
	}
	sets := config.NewLabelSets(prompts)
	agentLabels := agentLabelsFor(prompts)
	ciGateByLabel := map[string]string{"loop/code-done": "loop/code-ci-pending"}

	// loopWaitBucket maps the timeline WaitReason of an issue's *trailing*
	// segment to the same coarse bucket ClassifyWait produces, so the two
	// vocabularies can be compared directly. Only the "current wait" reasons
	// are relevant here; historical run-outcome reasons never appear on a
	// parked issue's trailing segment.
	loopWaitBucket := func(r loop.WaitReason) WaitState {
		switch r {
		case loop.WaitForDecision:
			return WaitStateHuman
		case loop.WaitForCI:
			return WaitStateCI
		default:
			return WaitStateAgent
		}
	}

	epoch := time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)
	at := func(m int) time.Time { return epoch.Add(time.Duration(m) * time.Minute) }

	// parkedOnOutputLabel builds the event history of an issue that ran a step
	// to success and is now parked on its terminal output label — the loop
	// records the output label a moment after the run-end (the real ordering
	// that #644/#1180 exercised).
	parkedOnOutputLabel := func(p *config.Prompt) []loop.Event {
		return []loop.Event{
			{Kind: loop.EventLabelAdded, At: at(0), Label: p.InputLabel},
			{Kind: loop.EventLabelRemoved, At: at(1), Label: p.InputLabel},
			{Kind: loop.EventLabelAdded, At: at(1), Label: p.InProcessLabel},
			{Kind: loop.EventRunStart, At: at(1).Add(time.Second), RunName: "run-1"},
			{Kind: loop.EventRunEnd, At: at(3), RunName: "run-1", Success: true},
			{Kind: loop.EventLabelAdded, At: at(4), Label: p.OutputLabel},
			{Kind: loop.EventLabelRemoved, At: at(4), Label: p.InProcessLabel},
		}
	}

	trailingReason := func(events []loop.Event) loop.WaitReason {
		segs := loop.BuildTimeline(events, at(30), sets)
		if len(segs) == 0 {
			t.Fatalf("expected segments, got none")
		}
		return segs[len(segs)-1].Reason
	}

	for _, p := range prompts {
		// Terminal output label: both classifiers must say "waiting for human".
		gotLoop := loopWaitBucket(trailingReason(parkedOnOutputLabel(p)))
		iv := IssueView{
			Labels: []string{p.OutputLabel},
			Result: &agent.Result{Success: true},
		}
		gotCol := ClassifyWait(iv, ciGateByLabel[p.OutputLabel], agentLabels)
		if gotLoop != gotCol {
			t.Errorf("prompt %q output label %q: timeline bucket = %q, column = %q (must agree)",
				p.Name, p.OutputLabel, gotLoop, gotCol)
		}
		if gotCol != WaitStateHuman {
			t.Errorf("prompt %q output label %q: want WaitStateHuman on both sides, got %q",
				p.Name, p.OutputLabel, gotCol)
		}

		// Fresh input label with no run yet: both must say "waiting for agent".
		gotLoopInput := loopWaitBucket(trailingReason([]loop.Event{
			{Kind: loop.EventLabelAdded, At: at(0), Label: p.InputLabel},
		}))
		gotColInput := ClassifyWait(IssueView{Labels: []string{p.InputLabel}}, ciGateByLabel[p.InputLabel], agentLabels)
		if gotLoopInput != gotColInput {
			t.Errorf("prompt %q input label %q: timeline bucket = %q, column = %q (must agree)",
				p.Name, p.InputLabel, gotLoopInput, gotColInput)
		}
		if gotColInput != WaitStateAgent {
			t.Errorf("prompt %q input label %q: want WaitStateAgent on both sides, got %q",
				p.Name, p.InputLabel, gotColInput)
		}
	}
}
