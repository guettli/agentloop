package loop

import (
	"strings"
	"testing"
	"time"
)

// waitStateSegments returns a tiny segment list whose trailing reason can
// be picked by the caller. The renderer only ever looks at the last
// element, so a one-segment slice is enough for every case below.
func waitStateSegments(reason WaitReason) []Segment {
	t0 := time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)
	return []Segment{
		{
			From:      t0,
			To:        t0.Add(2 * time.Minute),
			Reason:    reason,
			FromEvent: Event{Kind: EventLabelAdded, At: t0, Label: "loop/plan-done"},
			ToEvent:   Event{Kind: EventLabelAdded, At: t0.Add(2 * time.Minute), Label: "loop/code"},
		},
	}
}

func TestRenderWaitStateNoteEmptyReturnsEmpty(t *testing.T) {
	if got := renderWaitStateNote(nil, false); got != "" {
		t.Errorf("nil segs should render empty, got %q", got)
	}
	if got := renderWaitStateNote([]Segment{}, true); got != "" {
		t.Errorf("empty segs should render empty even with waitingOnDeps, got %q", got)
	}
}

// TestRenderWaitStateNoteMirrorsTimelineChips asserts the sharing contract
// with renderWaitReason: every WaitReason renders the same chip the
// timeline table's trailing row would render. If renderWaitReason gains a
// new case, this test forces the caller to add it here too.
func TestRenderWaitStateNoteMirrorsTimelineChips(t *testing.T) {
	cases := []WaitReason{
		WaitForDecision,
		WaitForAgent,
		WaitForCI,
		AgentRanOk,
		AgentRanFailed,
		AgentRunning,
	}
	for _, r := range cases {
		got := renderWaitStateNote(waitStateSegments(r), false)
		want := "**Current state:** " + renderWaitReason(r)
		if got != want {
			t.Errorf("renderWaitStateNote(%q) = %q, want %q", r, got, want)
		}
	}
}

// TestRenderWaitStateNoteWaitingOnDeps verifies the one place the top
// note diverges from the timeline column: WaitForAgent + an existing
// agentloop:waiting block becomes "waiting for depends-on issue".
func TestRenderWaitStateNoteWaitingOnDeps(t *testing.T) {
	got := renderWaitStateNote(waitStateSegments(WaitForAgent), true)
	if !strings.Contains(got, "💤 waiting for depends-on issue") {
		t.Errorf("expected the depends-on specialisation, got %q", got)
	}
	// Other reasons must not be rewritten — a running run, a CI gate or a
	// human-decision wait is still its own thing even when the issue has
	// unmet deps for some other reason.
	for _, r := range []WaitReason{WaitForDecision, WaitForCI, AgentRanOk, AgentRanFailed, AgentRunning} {
		got := renderWaitStateNote(waitStateSegments(r), true)
		want := "**Current state:** " + renderWaitReason(r)
		if got != want {
			t.Errorf("waitingOnDeps must only specialise WaitForAgent; reason=%q got %q want %q", r, got, want)
		}
	}
}

func TestApplyWaitStateNoteUpsertsAtTop(t *testing.T) {
	const open = "<!-- agentloop:waitstate -->"
	const close = "<!-- /agentloop:waitstate -->"
	body := "Feature foo.\n\nDescription.\n"
	got := applyWaitStateNote(body, waitStateSegments(WaitForDecision), false)
	if !strings.HasSuffix(strings.TrimRight(got, "\n"), strings.TrimRight(body, "\n")) {
		t.Errorf("note should be prepended above the original body, got:\n%q", got)
	}
	if !strings.Contains(got, open) || !strings.Contains(got, close) {
		t.Errorf("missing marker tags: %q", got)
	}
	if !strings.Contains(got, "**Current state:**") {
		t.Errorf("expected the Current state prefix, got: %q", got)
	}
}

// TestApplyWaitStateNoteReplacesInPlace covers the same "preserve user-
// moved block" semantics as the plan / timeline sections: when the markers
// are already present, the section is rewritten where it stands instead
// of being re-prepended.
func TestApplyWaitStateNoteReplacesInPlace(t *testing.T) {
	const open = "<!-- agentloop:waitstate -->"
	const close = "<!-- /agentloop:waitstate -->"
	body := "Feature.\n\n" + open + "\nold content\n" + close + "\n\nMore description.\n"
	got := applyWaitStateNote(body, waitStateSegments(WaitForAgent), false)
	if strings.Contains(got, "old content") {
		t.Errorf("stale content should have been replaced, got: %q", got)
	}
	if !strings.Contains(got, "**Current state:**") {
		t.Errorf("new content missing, got: %q", got)
	}
	if !strings.Contains(got, "More description.") {
		t.Errorf("trailing text should survive, got: %q", got)
	}
}

func TestApplyWaitStateNoteStripsWhenNoSegments(t *testing.T) {
	const open = "<!-- agentloop:waitstate -->"
	const close = "<!-- /agentloop:waitstate -->"
	body := open + "\nstale\n" + close + "\n\nFeature.\n"
	got := applyWaitStateNote(body, nil, false)
	if strings.Contains(got, open) || strings.Contains(got, close) {
		t.Errorf("block should have been stripped: %q", got)
	}
	if !strings.Contains(got, "Feature.") {
		t.Errorf("original body should survive: %q", got)
	}
}

func TestApplyWaitStateNoteIdempotent(t *testing.T) {
	body := "Feature.\n"
	first := applyWaitStateNote(body, waitStateSegments(WaitForDecision), false)
	second := applyWaitStateNote(first, waitStateSegments(WaitForDecision), false)
	if first != second {
		t.Errorf("re-applying the same segments should be byte-identical\nfirst:\n%q\nsecond:\n%q", first, second)
	}
}

// TestApplyWaitStateAndTimelineCoexist asserts the two managed blocks
// share the body without conflict: the wait-state note sits at the top,
// the timeline table at the bottom, and the user's original description
// is preserved between them.
func TestApplyWaitStateAndTimelineCoexist(t *testing.T) {
	segs := waitStateSegments(WaitForDecision)
	body := "Feature foo.\nDescription.\n"
	got := applyWaitStateNote(body, segs, false)
	got = applyTimelineSection(got, segs)

	waitOpen := strings.Index(got, "<!-- agentloop:waitstate -->")
	descIdx := strings.Index(got, "Feature foo.")
	tlOpen := strings.Index(got, "<!-- agentloop:timeline -->")
	if waitOpen < 0 || descIdx < 0 || tlOpen < 0 {
		t.Fatalf("missing one of the expected fragments:\n%s", got)
	}
	if waitOpen >= descIdx || descIdx >= tlOpen {
		t.Errorf("expected wait-state above description above timeline, got positions wait=%d desc=%d timeline=%d:\n%s",
			waitOpen, descIdx, tlOpen, got)
	}
}
