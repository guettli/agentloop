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

// TestRenderWaitStateNoteFreshIssue: an open issue with no classified
// segment yet and no loop/* label reads as "won't process" — agentloop only
// processes issues with a loop/* label, so the reporter needs to see that a
// human still has to classify the issue (#625).
func TestRenderWaitStateNoteFreshIssue(t *testing.T) {
	got := renderWaitStateNote(nil, nil, true, false, true, waitStateCooldown{})
	if !strings.HasPrefix(got, "**Current state:**") {
		t.Errorf("expected the Current state prefix, got %q", got)
	}
	if !strings.Contains(got, "won't process") || !strings.Contains(got, "`loop/…` label") {
		t.Errorf("expected the won't-process wording naming the loop/… label, got %q", got)
	}
	// Same for an empty (non-nil) slice, even with waiting deps set.
	if got := renderWaitStateNote([]Segment{}, []int{123}, true, false, true, waitStateCooldown{}); !strings.Contains(got, "won't process") {
		t.Errorf("empty segs should still render the won't-process wording, got %q", got)
	}
}

// TestRenderWaitStateNoteFreshIssueWithLoopLabel pins the defensive fallback
// (#625): when a loop/* label is already set but the timeline hasn't been
// rebuilt yet (empty segs), we still render the older "received, queued"
// acknowledgement rather than the misleading "won't process" note.
func TestRenderWaitStateNoteFreshIssueWithLoopLabel(t *testing.T) {
	got := renderWaitStateNote(nil, nil, true, true, true, waitStateCooldown{})
	if !strings.Contains(got, "received") {
		t.Errorf("with a loop/* label set the fallback should be the received wording, got %q", got)
	}
	if strings.Contains(got, "won't process") {
		t.Errorf("with a loop/* label set we must not render the won't-process wording, got %q", got)
	}
}

// TestRenderWaitStateNoteDisallowedAuthor pins the #872 fix: an open issue
// whose author is not in the usernames/botUsernames allowlist reads as
// "won't process" naming the author as the reason — the misleading
// "no loop/… label" text is suppressed, because adding a loop/* label later
// would not change the author verdict.
func TestRenderWaitStateNoteDisallowedAuthor(t *testing.T) {
	// No loop/* label, no segments: names the author, not the label.
	got := renderWaitStateNote(nil, nil, true, false, false, waitStateCooldown{})
	if !strings.Contains(got, "won't process") || !strings.Contains(got, "`usernames` allowlist") {
		t.Errorf("expected the won't-process wording naming the usernames allowlist, got %q", got)
	}
	if strings.Contains(got, "`loop/…` label") {
		t.Errorf("must not blame the missing loop/… label when the real reason is the author, got %q", got)
	}
	// The author verdict still wins once a human has added a loop/* label.
	got = renderWaitStateNote(nil, nil, true, true, false, waitStateCooldown{})
	if !strings.Contains(got, "`usernames` allowlist") {
		t.Errorf("a loop/* label added after the fact must not mask the author reason, got %q", got)
	}
	if strings.Contains(got, "received") {
		t.Errorf("must not render the received/queued acknowledgement for a disallowed author, got %q", got)
	}
	// And it wins even when the timeline has classified segments — the issue
	// still won't be processed, so the top note must not pretend otherwise.
	got = renderWaitStateNote(waitStateSegments(WaitForDecision), nil, true, true, false, waitStateCooldown{})
	if !strings.Contains(got, "`usernames` allowlist") {
		t.Errorf("timeline-derived chips must not override the author-skip note, got %q", got)
	}
}

// TestRenderWaitStateNoteClosed: a closed issue renders the terminal
// "closed" chip rather than a live wait reason — nobody is waiting on a
// closed issue (#591). "Closed" wins over the labelless "won't process"
// note too: a closed issue is done, regardless of whether it ever carried
// a loop/* label.
func TestRenderWaitStateNoteClosed(t *testing.T) {
	got := renderWaitStateNote(waitStateSegments(WaitForDecision), nil, false, true, true, waitStateCooldown{})
	if !strings.Contains(got, "closed") {
		t.Errorf("a closed issue should render the closed chip, got %q", got)
	}
	// Even with no segments, a closed issue is "closed" — not "received"
	// and not "won't process", regardless of whether a loop/* label is set.
	if got := renderWaitStateNote(nil, nil, false, false, true, waitStateCooldown{}); strings.Contains(got, "received") || strings.Contains(got, "won't process") {
		t.Errorf("a closed issue must render the closed chip only, got %q", got)
	}
	// A closed issue by a disallowed author is still just "closed" — the
	// terminal state overrides the author verdict.
	if got := renderWaitStateNote(nil, nil, false, false, false, waitStateCooldown{}); !strings.Contains(got, "closed") || strings.Contains(got, "won't process") {
		t.Errorf("a closed issue by a disallowed author must still render the closed chip only, got %q", got)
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
		got := renderWaitStateNote(waitStateSegments(r), nil, true, true, true, waitStateCooldown{})
		want := "**Current state:** " + renderWaitReason(r)
		if got != want {
			t.Errorf("renderWaitStateNote(%q) = %q, want %q", r, got, want)
		}
	}
}

// TestRenderWaitStateNoteWaitingOnDeps verifies the one place the top
// note diverges from the timeline column: WaitForAgent + an existing
// agentloop:waiting block becomes "waiting for depends-on issue #N", with
// the "#N" reference letting the reader click straight through to the
// blocking issue on GitHub (#862).
func TestRenderWaitStateNoteWaitingOnDeps(t *testing.T) {
	got := renderWaitStateNote(waitStateSegments(WaitForAgent), []int{42}, true, true, true, waitStateCooldown{})
	if !strings.Contains(got, "💤 waiting for depends-on issue #42") {
		t.Errorf("expected the depends-on specialisation naming the blocking issue, got %q", got)
	}
	// Multiple unmet deps are all named so the reader can jump to each of
	// them. The wording pluralises ("issues") and joins the references with
	// commas so GitHub auto-links every entry.
	got = renderWaitStateNote(waitStateSegments(WaitForAgent), []int{7, 42}, true, true, true, waitStateCooldown{})
	if !strings.Contains(got, "💤 waiting for depends-on issues #7, #42") {
		t.Errorf("expected the multi-dep wording, got %q", got)
	}
	// Other reasons must not be rewritten — a running run, a CI gate or a
	// human-decision wait is still its own thing even when the issue has
	// unmet deps for some other reason.
	for _, r := range []WaitReason{WaitForDecision, WaitForCI, AgentRanOk, AgentRanFailed, AgentRunning} {
		got := renderWaitStateNote(waitStateSegments(r), []int{42}, true, true, true, waitStateCooldown{})
		want := "**Current state:** " + renderWaitReason(r)
		if got != want {
			t.Errorf("waiting-deps must only specialise WaitForAgent; reason=%q got %q want %q", r, got, want)
		}
	}
	// An empty deps list must not specialise the chip, even for WaitForAgent
	// — the caller signals "no unmet deps" by passing nil / empty.
	got = renderWaitStateNote(waitStateSegments(WaitForAgent), nil, true, true, true, waitStateCooldown{})
	if strings.Contains(got, "depends-on") {
		t.Errorf("empty deps must not render the depends-on wording, got %q", got)
	}
}

func TestApplyWaitStateNoteUpsertsAtTop(t *testing.T) {
	const open = "<!-- agentloop:waitstate -->"
	const close = "<!-- /agentloop:waitstate -->"
	body := "Feature foo.\n\nDescription.\n"
	got := applyWaitStateNote(body, waitStateSegments(WaitForDecision), nil, true, true, true, waitStateCooldown{})
	if !strings.HasPrefix(got, open) {
		t.Errorf("wait-state block must sit at the very top of the body, got:\n%q", got)
	}
	if !strings.Contains(got, open) || !strings.Contains(got, close) {
		t.Errorf("missing marker tags: %q", got)
	}
	if !strings.Contains(got, "Description.") {
		t.Errorf("original body should be preserved, got: %q", got)
	}
	if !strings.Contains(got, "**Current state:**") {
		t.Errorf("expected the Current state prefix, got: %q", got)
	}
}

// TestApplyWaitStateNoteFreshIssueWritesBlock: an open issue with no
// segments and no loop/* label still gets the block written — the block is
// no longer stripped when segs is empty (#591), and the wording explains
// that agentloop won't process the issue until a loop/* label is set (#625).
func TestApplyWaitStateNoteFreshIssueWritesBlock(t *testing.T) {
	const open = "<!-- agentloop:waitstate -->"
	body := "Feature.\n"
	got := applyWaitStateNote(body, nil, nil, true, false, true, waitStateCooldown{})
	if !strings.HasPrefix(got, open) {
		t.Errorf("empty segs on an open issue must still write the block at the top, got:\n%q", got)
	}
	if !strings.Contains(got, "won't process") || !strings.Contains(got, "`loop/…` label") {
		t.Errorf("expected the won't-process wording naming the loop/… label, got:\n%q", got)
	}
	if !strings.Contains(got, "Feature.") {
		t.Errorf("original body should survive, got:\n%q", got)
	}
}

// TestApplyWaitStateNoteForcesTopOverUILink: even when the body already
// carries the agentloop:ui-link block at the top, applyWaitStateNote
// force-tops the wait-state block above it (#591).
func TestApplyWaitStateNoteForcesTopOverUILink(t *testing.T) {
	body := "<!-- agentloop:ui-link -->\n[Open in AgentLoop UI](https://example/issues/r/1)\n<!-- /agentloop:ui-link -->\n\nFeature.\n"
	got := applyWaitStateNote(body, waitStateSegments(WaitForDecision), nil, true, true, true, waitStateCooldown{})
	waitIdx := strings.Index(got, "<!-- agentloop:waitstate -->")
	uiIdx := strings.Index(got, "<!-- agentloop:ui-link -->")
	if waitIdx != 0 {
		t.Errorf("wait-state block must be at offset 0, got %d:\n%s", waitIdx, got)
	}
	if uiIdx < 0 || uiIdx < waitIdx {
		t.Errorf("ui-link block must survive and sit below the wait-state block, wait=%d ui=%d:\n%s", waitIdx, uiIdx, got)
	}
}

// TestApplyWaitStateNoteReplacesInPlace covers the force-top semantics: when
// the markers are already present, the section is rebuilt at the top.
func TestApplyWaitStateNoteReplacesInPlace(t *testing.T) {
	const open = "<!-- agentloop:waitstate -->"
	const close = "<!-- /agentloop:waitstate -->"
	body := "Feature.\n\n" + open + "\nold content\n" + close + "\n\nMore description.\n"
	got := applyWaitStateNote(body, waitStateSegments(WaitForAgent), nil, true, true, true, waitStateCooldown{})
	if strings.Contains(got, "old content") {
		t.Errorf("stale content should have been replaced, got: %q", got)
	}
	if strings.Count(got, open) != 1 {
		t.Errorf("there must be exactly one wait-state block, got: %q", got)
	}
	if !strings.Contains(got, "**Current state:**") {
		t.Errorf("new content missing, got: %q", got)
	}
	if !strings.Contains(got, "More description.") {
		t.Errorf("trailing text should survive, got: %q", got)
	}
}

// TestApplyWaitStateNoteEvictsSeenBlock covers the #591 rollout: a body that
// still carries the legacy agentloop:seen block has it removed in the same
// write that upserts the wait-state block, so the reader never sees two
// "Current state:" lines.
func TestApplyWaitStateNoteEvictsSeenBlock(t *testing.T) {
	body := "<!-- agentloop:seen -->\n**Current state:** 👀 AgentLoop received this issue and queued it for processing.\n<!-- /agentloop:seen -->\n\nFeature.\n"
	got := applyWaitStateNote(body, waitStateSegments(WaitForAgent), nil, true, true, true, waitStateCooldown{})
	if strings.Contains(got, "<!-- agentloop:seen -->") {
		t.Errorf("legacy seen block should have been evicted, got:\n%q", got)
	}
	if !strings.Contains(got, "<!-- agentloop:waitstate -->") {
		t.Errorf("wait-state block should have been written, got:\n%q", got)
	}
	if !strings.Contains(got, "Feature.") {
		t.Errorf("original body should survive, got:\n%q", got)
	}
}

func TestApplyWaitStateNoteIdempotent(t *testing.T) {
	body := "Feature.\n"
	first := applyWaitStateNote(body, waitStateSegments(WaitForDecision), nil, true, true, true, waitStateCooldown{})
	second := applyWaitStateNote(first, waitStateSegments(WaitForDecision), nil, true, true, true, waitStateCooldown{})
	if first != second {
		t.Errorf("re-applying the same segments should be byte-identical\nfirst:\n%q\nsecond:\n%q", first, second)
	}
}

// TestRenderWaitStateNoteRateLimitCooldown pins the #916 chip: an active
// rate-limit cooldown overrides the timeline-derived "waiting for agent"
// text with a "paused — Anthropic quota resumes at …" note that names the
// reset time. The old design leaned on a per-tick comment (which repeated
// itself because rateLimitWait's 30-minute cap keeps advancing until); the
// chip is idempotent because it is rewritten in place on every tick.
func TestRenderWaitStateNoteRateLimitCooldown(t *testing.T) {
	until := time.Date(2026, 7, 18, 14, 17, 2, 0, time.UTC)
	cd := waitStateCooldown{Until: until}
	got := renderWaitStateNote(waitStateSegments(WaitForAgent), nil, true, true, true, cd)
	if !strings.Contains(got, "🚦 paused — Anthropic quota resumes at 2026-07-18T14:17:02Z") {
		t.Errorf("expected the rate-limit chip naming the reset time, got %q", got)
	}
	// The cooldown wins over the timeline-derived reason: a "waiting for
	// agent" text would misdirect a reader into thinking a run might start.
	if strings.Contains(got, "waiting for agent") {
		t.Errorf("cooldown chip must replace the timeline-derived text, got %q", got)
	}
}

// TestRenderWaitStateNoteAuthCooldown covers the auth-hold variant: the chip
// carries no timestamp because the backstop is not the primary release
// signal — an operator reconnect is.
func TestRenderWaitStateNoteAuthCooldown(t *testing.T) {
	cd := waitStateCooldown{
		Until:  time.Date(2026, 7, 18, 14, 17, 2, 0, time.UTC),
		Reason: cooldownReasonAuth,
	}
	got := renderWaitStateNote(waitStateSegments(WaitForAgent), nil, true, true, true, cd)
	if !strings.Contains(got, "🔐 paused — Claude subscription needs re-authentication") {
		t.Errorf("expected the auth-hold chip, got %q", got)
	}
	if strings.Contains(got, "2026-") {
		t.Errorf("auth chip must not name a timestamp (the backstop is not the release signal), got %q", got)
	}
}

// TestRenderWaitStateNoteCooldownRespectsTerminal: cooldown must not override
// the closed / disallowed-author chips. Closed is terminal (nobody is waiting
// on it), disallowed-author is structural (agentloop never processes the
// issue), and both are truer than "the loop is paused".
func TestRenderWaitStateNoteCooldownRespectsTerminal(t *testing.T) {
	cd := waitStateCooldown{Until: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	if got := renderWaitStateNote(nil, nil, false, true, true, cd); !strings.Contains(got, "closed") {
		t.Errorf("closed must win over cooldown, got %q", got)
	}
	got := renderWaitStateNote(nil, nil, true, true, false, cd)
	if !strings.Contains(got, "`usernames` allowlist") {
		t.Errorf("disallowed author must win over cooldown, got %q", got)
	}
	if strings.Contains(got, "paused") {
		t.Errorf("disallowed author chip must not mention the pause, got %q", got)
	}
}

// TestRenderWaitStateNoteZeroCooldownFallsThrough: a zero-value cooldown
// means "no active cooldown" — the caller (syncTimelineSection) has already
// filtered elapsed or auto-released cooldowns to the zero value, so the chip
// falls through to the normal timeline-derived text.
func TestRenderWaitStateNoteZeroCooldownFallsThrough(t *testing.T) {
	got := renderWaitStateNote(waitStateSegments(WaitForAgent), nil, true, true, true, waitStateCooldown{})
	if !strings.Contains(got, "💤 waiting for agent") {
		t.Errorf("zero cooldown must fall through to the timeline chip, got %q", got)
	}
	if strings.Contains(got, "paused") {
		t.Errorf("zero cooldown must not render the paused chip, got %q", got)
	}
}

// TestRenderWaitStateNoteCooldownScopedToWaitingForAgent pins the #924 fix:
// the paused chip is only shown when the trailing segment says the issue is
// waiting for an agent. On any other reason — human review of a green PR
// (WaitForDecision), a run in flight (AgentRunning), or a CI gate
// (WaitForCI) — the loop-wide cooldown does not affect what happens next,
// so the pause note would be misleading noise.
func TestRenderWaitStateNoteCooldownScopedToWaitingForAgent(t *testing.T) {
	cd := waitStateCooldown{Until: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	cases := []struct {
		reason WaitReason
		want   string
	}{
		{WaitForDecision, "💤 waiting for human"},
		{WaitForCI, "🟡 CI"},
		{AgentRunning, "▶️ agent working"},
		{AgentRanOk, "✅ agent ran"},
		{AgentRanFailed, "❌ agent failed"},
	}
	for _, tc := range cases {
		got := renderWaitStateNote(waitStateSegments(tc.reason), nil, true, true, true, cd)
		if !strings.Contains(got, tc.want) {
			t.Errorf("reason=%q: expected timeline chip %q, got %q", tc.reason, tc.want, got)
		}
		if strings.Contains(got, "paused") {
			t.Errorf("reason=%q: cooldown chip must not appear on non-agent-wait reasons, got %q", tc.reason, got)
		}
	}
	// The WaitForAgent baseline still surfaces the paused chip so a reader
	// knows the imminent dispatch is on hold.
	got := renderWaitStateNote(waitStateSegments(WaitForAgent), nil, true, true, true, cd)
	if !strings.Contains(got, "🚦 paused") {
		t.Errorf("WaitForAgent + cooldown should still render the paused chip, got %q", got)
	}
}

// TestApplyWaitStateAndTimelineCoexist asserts the two managed blocks
// share the body without conflict: the wait-state note sits at the top,
// the timeline table at the bottom, and the user's original description
// is preserved between them.
func TestApplyWaitStateAndTimelineCoexist(t *testing.T) {
	segs := waitStateSegments(WaitForDecision)
	body := "Feature foo.\nDescription.\n"
	got := applyWaitStateNote(body, segs, nil, true, true, true, waitStateCooldown{})
	got = applyTimelineSection(got, segs, true, "agentloop", 1326)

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
