package loop

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// sampleSegments returns a minimal-but-realistic segment list the render
// tests can share. One completed-run stretch and one CI wait covers the two
// rendering shapes (sub-minute + multi-minute) and the two interesting
// WaitReasons.
func sampleSegments() []Segment {
	t0 := time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)
	return []Segment{
		{
			From:      t0,
			To:        t0.Add(2 * time.Minute),
			Reason:    AgentRanOk,
			FromEvent: Event{Kind: EventRunStart, At: t0, RunName: "run-1"},
			ToEvent:   Event{Kind: EventRunEnd, At: t0.Add(2 * time.Minute), RunName: "run-1", Success: true},
		},
		{
			From:      t0.Add(2 * time.Minute),
			To:        t0.Add(17 * time.Minute),
			Reason:    WaitForCI,
			FromEvent: Event{Kind: EventRunEnd, At: t0.Add(2 * time.Minute), RunName: "run-1", Success: true},
			ToEvent:   Event{Kind: EventLabelAdded, At: t0.Add(17 * time.Minute), Label: "loop/code-done"},
		},
	}
}

func TestRenderTimelineSectionContainsHeaderAndRows(t *testing.T) {
	out := renderTimelineSection(sampleSegments(), false, "agentloop", 1326)
	if !strings.Contains(out, "<details>") {
		t.Errorf("expected a <details> wrapper, got:\n%s", out)
	}
	if !strings.Contains(out, "<summary>") {
		t.Errorf("expected a <summary>, got:\n%s", out)
	}
	// Section is a collapsible details/summary block — no leftover
	// indicator that would imply it is rendered expanded.
	if strings.Contains(out, "<details open") {
		t.Errorf("section should be collapsed by default, got:\n%s", out)
	}
	if !strings.Contains(out, "| When | Event | Duration | Waiting on |") {
		t.Errorf("expected the table header, got:\n%s", out)
	}
	if !strings.Contains(out, "agent run started") || !strings.Contains(out, "agent run succeeded") {
		t.Errorf("expected run-start / run-success rows, got:\n%s", out)
	}
	if !strings.Contains(out, "🟡 CI") {
		t.Errorf("expected the CI wait chip, got:\n%s", out)
	}
}

// TestRenderTimelineSectionLinksRunRows guards issue #1326: every agent-run row
// deep-links its event text to that run's page in the AgentLoop web UI, while a
// footer links the whole block to the live per-issue timeline. Non-run rows
// (label changes) stay plain text.
func TestRenderTimelineSectionLinksRunRows(t *testing.T) {
	out := renderTimelineSection(sampleSegments(), false, "agentloop", 1326)
	// The run-start row links to the run's UI page.
	if want := "[agent run started](https://agentloop.thomas-guettler.de/issues/agentloop/1326/runs/run-1)"; !strings.Contains(out, want) {
		t.Errorf("expected run-start row deep-linked to its run, want %q, got:\n%s", want, out)
	}
	// The run-end row (headline of the following CI-wait segment) links too.
	if want := "[agent run succeeded](https://agentloop.thomas-guettler.de/issues/agentloop/1326/runs/run-1)"; !strings.Contains(out, want) {
		t.Errorf("expected run-end row deep-linked to its run, want %q, got:\n%s", want, out)
	}
	// The footer links the whole timeline back into the UI.
	if want := "[View the live timeline in the AgentLoop UI](https://agentloop.thomas-guettler.de/issues/agentloop/1326)"; !strings.Contains(out, want) {
		t.Errorf("expected a footer link into the UI, want %q, got:\n%s", want, out)
	}
	// The footer sits inside the collapsible block, above the closing tag.
	if strings.Index(out, "View the live timeline") > strings.Index(out, "</details>") {
		t.Errorf("footer link should be inside the <details> block, got:\n%s", out)
	}
}

// TestRenderTimelineSectionNoLoopNameSkipsLinks guards that an empty loopName
// (the test/no-UI path) renders bare text with no run links and no footer, so
// the link wiring never fabricates a broken URL from a missing loop identity.
func TestRenderTimelineSectionNoLoopNameSkipsLinks(t *testing.T) {
	out := renderTimelineSection(sampleSegments(), false, "", 0)
	if strings.Contains(out, "https://agentloop.thomas-guettler.de") {
		t.Errorf("no loop name should mean no UI links, got:\n%s", out)
	}
	if strings.Contains(out, "View the live timeline") {
		t.Errorf("no loop name should mean no footer link, got:\n%s", out)
	}
	// The bare event text still renders.
	if !strings.Contains(out, "| agent run started |") {
		t.Errorf("expected the plain run-start row, got:\n%s", out)
	}
}

// TestRenderTimelineLabelRowsNotLinked guards that only agent-run rows are
// linked: a label-change row carries no run, so it stays plain text even when a
// loop name is supplied (issue #1326).
func TestRenderTimelineLabelRowsNotLinked(t *testing.T) {
	t0 := time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)
	segs := []Segment{{
		From:      t0,
		To:        t0.Add(5 * time.Minute),
		Reason:    WaitForAgent,
		FromEvent: Event{Kind: EventLabelAdded, At: t0, Label: "loop/plan"},
		ToEvent:   Event{Kind: EventLabelAdded, At: t0.Add(5 * time.Minute), Label: "loop/code"},
	}}
	out := renderTimelineSection(segs, false, "agentloop", 1326)
	if !strings.Contains(out, "| label `loop/plan` set |") {
		t.Errorf("label row should render as plain text, got:\n%s", out)
	}
	if strings.Contains(out, "[label `loop/plan` set]") {
		t.Errorf("label row must not be wrapped in a run link, got:\n%s", out)
	}
}

func TestRenderTimelineSectionEmptyReturnsEmpty(t *testing.T) {
	if got := renderTimelineSection(nil, false, "agentloop", 1326); got != "" {
		t.Errorf("nil segs should render empty, got %q", got)
	}
}

func TestApplyTimelineSectionUpsertsAtBottom(t *testing.T) {
	const open = "<!-- agentloop:timeline -->"
	const close = "<!-- /agentloop:timeline -->"
	body := "Feature foo.\n\nDescription.\n"
	got := applyTimelineSection(body, sampleSegments(), false, "agentloop", 1326)
	if !strings.HasPrefix(got, body) {
		t.Errorf("timeline block should be appended below the original body, got:\n%q", got)
	}
	if !strings.Contains(got, open) || !strings.Contains(got, close) {
		t.Errorf("missing marker tags: %q", got)
	}
}

func TestApplyTimelineSectionReplacesInPlace(t *testing.T) {
	const open = "<!-- agentloop:timeline -->"
	const close = "<!-- /agentloop:timeline -->"
	body := "Feature.\n\n" + open + "\nold content\n" + close + "\n"
	got := applyTimelineSection(body, sampleSegments(), false, "agentloop", 1326)
	if strings.Contains(got, "old content") {
		t.Errorf("stale content should have been replaced, got: %q", got)
	}
	if !strings.Contains(got, "agent run started") {
		t.Errorf("new content missing, got: %q", got)
	}
}

func TestApplyTimelineSectionStripsWhenNoSegments(t *testing.T) {
	const open = "<!-- agentloop:timeline -->"
	const close = "<!-- /agentloop:timeline -->"
	body := "Feature.\n\n" + open + "\nold content\n" + close + "\n"
	got := applyTimelineSection(body, nil, false, "agentloop", 1326)
	if strings.Contains(got, open) || strings.Contains(got, close) {
		t.Errorf("block should have been stripped: %q", got)
	}
	if !strings.Contains(got, "Feature.") {
		t.Errorf("original body should survive: %q", got)
	}
}

func TestApplyTimelineSectionIdempotent(t *testing.T) {
	body := "Feature.\n"
	first := applyTimelineSection(body, sampleSegments(), false, "agentloop", 1326)
	second := applyTimelineSection(first, sampleSegments(), false, "agentloop", 1326)
	if first != second {
		t.Errorf("re-applying the same segments should be byte-identical\nfirst:\n%q\nsecond:\n%q", first, second)
	}
}

// TestRenderTimelineOpenTrailingIsStableAcrossNow is the regression guard for
// #665: an open issue's trailing segment ends at "now", so before the fix its
// Duration cell grew every poll and rewrote the issue body — a PATCH plus a
// forced re-GET on every tick (~45% of all forge API traffic). With
// openTrailing=true the trailing Duration renders as a stable placeholder, so
// advancing "now" (with no new events) produces a byte-identical body.
func TestRenderTimelineOpenTrailingIsStableAcrossNow(t *testing.T) {
	t0 := time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)
	events := []Event{{Kind: EventLabelAdded, At: t0, Label: "loop/plan"}}

	early := BuildTimeline(events, t0.Add(3*time.Minute), tlSets())
	late := BuildTimeline(events, t0.Add(90*time.Minute), tlSets())

	// Sanity: the raw trailing durations really do differ across the two
	// "now"s, so a stable render is a genuine no-op guard, not a coincidence.
	if early[len(early)-1].Duration() == late[len(late)-1].Duration() {
		t.Fatalf("test setup broken: trailing durations should differ across now")
	}

	gotEarly := renderTimelineSection(early, true, "agentloop", 1326)
	gotLate := renderTimelineSection(late, true, "agentloop", 1326)
	if gotEarly != gotLate {
		t.Errorf("open timeline body changed as now advanced (churn):\nearly:\n%s\nlate:\n%s", gotEarly, gotLate)
	}
	if !strings.Contains(gotEarly, timelineOngoingDuration) {
		t.Errorf("trailing open segment should render the %q placeholder, got:\n%s", timelineOngoingDuration, gotEarly)
	}

	// A real structural change (a new event) MUST still update the body:
	// the fix must not freeze legitimate progress.
	withRun := append(append([]Event{}, events...),
		Event{Kind: EventRunStart, At: t0.Add(30 * time.Minute), RunName: "run-1"})
	gotAfterEvent := renderTimelineSection(BuildTimeline(withRun, t0.Add(90*time.Minute), tlSets()), true, "agentloop", 1326)
	if gotAfterEvent == gotLate {
		t.Errorf("a new event should change the timeline body, but it was identical:\n%s", gotAfterEvent)
	}
	// The now-completed first segment shows a real duration, not the placeholder.
	if !strings.Contains(gotAfterEvent, "30m") {
		t.Errorf("completed leading segment should show its real duration, got:\n%s", gotAfterEvent)
	}
}

// manySegments returns n back-to-back completed segments so the cap logic can
// be exercised. Each segment is one minute long; the FromEvent alternates so
// the rows are not byte-identical (not that the renderer cares).
func manySegments(n int) []Segment {
	t0 := time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)
	segs := make([]Segment, 0, n)
	for i := range n {
		from := t0.Add(time.Duration(i) * time.Minute)
		to := from.Add(time.Minute)
		segs = append(segs, Segment{
			From:      from,
			To:        to,
			Reason:    AgentRanFailed,
			FromEvent: Event{Kind: EventRunStart, At: from, RunName: "run"},
			ToEvent:   Event{Kind: EventRunEnd, At: to, RunName: "run"},
		})
	}
	return segs
}

// TestRenderTimelineSectionAtCapNoCollapse guards the boundary: exactly
// timelineMaxRows segments render every row with no collapse row (#1177).
func TestRenderTimelineSectionAtCapNoCollapse(t *testing.T) {
	out := renderTimelineSection(manySegments(timelineMaxRows), false, "agentloop", 1326)
	if strings.Contains(out, "earlier event") {
		t.Errorf("at exactly the cap there should be no collapse row, got:\n%s", out)
	}
	// timelineMaxRows data rows, counted via the leading "| 06-26" stamps.
	if got := strings.Count(out, "| 06-26 "); got != timelineMaxRows {
		t.Errorf("expected %d data rows, got %d:\n%s", timelineMaxRows, got, out)
	}
	if want := fmt.Sprintf("Timeline (%d steps)", timelineMaxRows); !strings.Contains(out, want) {
		t.Errorf("summary should report the full count %q, got:\n%s", want, out)
	}
}

// TestRenderTimelineSectionOverCapCollapses guards the collapse row: past the
// cap, only the last timelineMaxRows segments render and a single "+K earlier
// events" row stands in for the rest, while the summary keeps the true total.
func TestRenderTimelineSectionOverCapCollapses(t *testing.T) {
	total := timelineMaxRows + 5
	out := renderTimelineSection(manySegments(total), false, "agentloop", 1326)
	wantRow := fmt.Sprintf("| … | +%d earlier events | | |", total-timelineMaxRows)
	if !strings.Contains(out, wantRow) {
		t.Errorf("expected collapse row %q, got:\n%s", wantRow, out)
	}
	// Exactly one collapse row.
	if got := strings.Count(out, "earlier event"); got != 1 {
		t.Errorf("expected exactly one collapse row, got %d:\n%s", got, out)
	}
	// Only the last timelineMaxRows data rows are rendered.
	if got := strings.Count(out, "| 06-26 "); got != timelineMaxRows {
		t.Errorf("expected %d rendered data rows, got %d:\n%s", timelineMaxRows, got, out)
	}
	if want := fmt.Sprintf("Timeline (%d steps)", total); !strings.Contains(out, want) {
		t.Errorf("summary should report the full total %q, got:\n%s", want, out)
	}
	// The oldest segment (12:00) is collapsed away; the newest is kept.
	if strings.Contains(out, "| 06-26 12:00 ") {
		t.Errorf("oldest segment should be collapsed, got:\n%s", out)
	}
}

// TestRenderTimelineSectionOverCapKeepsOpenTrailing guards that the "ongoing"
// placeholder still lands on the true last segment even when older segments
// are collapsed — the cap must not shift the openTrailing marker.
func TestRenderTimelineSectionOverCapKeepsOpenTrailing(t *testing.T) {
	out := renderTimelineSection(manySegments(timelineMaxRows+3), true, "agentloop", 1326)
	if got := strings.Count(out, timelineOngoingDuration); got != 1 {
		t.Errorf("expected exactly one %q cell on the trailing segment, got %d:\n%s",
			timelineOngoingDuration, got, out)
	}
	// The ongoing cell belongs to the last rendered table row.
	var lastRow string
	for _, ln := range strings.Split(out, "\n") {
		if strings.HasPrefix(ln, "| 06-26 ") {
			lastRow = ln
		}
	}
	if !strings.Contains(lastRow, timelineOngoingDuration) {
		t.Errorf("the trailing row should carry the ongoing placeholder, got last row: %q", lastRow)
	}
}

// TestRenderTimelineSingularEarlierEvent guards the pluralization of the
// collapse row: exactly one hidden segment reads "+1 earlier event".
func TestRenderTimelineSingularEarlierEvent(t *testing.T) {
	out := renderTimelineSection(manySegments(timelineMaxRows+1), false, "agentloop", 1326)
	if !strings.Contains(out, "| … | +1 earlier event | | |") {
		t.Errorf("expected singular collapse row, got:\n%s", out)
	}
	if strings.Contains(out, "earlier events") {
		t.Errorf("a single hidden segment should not pluralize, got:\n%s", out)
	}
}

func TestRenderWaitReason(t *testing.T) {
	cases := []struct {
		reason WaitReason
		want   string
	}{
		{WaitForDecision, "💤 waiting for human"},
		{WaitForAgent, "💤 waiting for agent"},
		{WaitForCI, "🟡 CI"},
		{AgentRanOk, "✅ agent ran"},
		{AgentRanFailed, "❌ agent failed"},
		{AgentRanRateLimited, "⏳ rate-limited"},
		{AgentRunning, "▶️ agent working"},
	}
	for _, c := range cases {
		if got := renderWaitReason(c.reason); got != c.want {
			t.Errorf("renderWaitReason(%q) = %q, want %q", c.reason, got, c.want)
		}
	}
}

// TestRenderTimelineEventRateLimited guards the human-readable event label for
// a quota-blocked run-end (issue #938): the timeline row must say "agent run
// rate-limited" instead of the generic "agent run failed" so retros can filter
// transient quota misses out from real crashes without opening output.json.
func TestRenderTimelineEventRateLimited(t *testing.T) {
	cases := []struct {
		name string
		e    Event
		want string
	}{
		{
			name: "successful run-end",
			e:    Event{Kind: EventRunEnd, Success: true},
			want: "agent run succeeded",
		},
		{
			name: "rate-limited run-end",
			e:    Event{Kind: EventRunEnd, Success: false, RateLimited: true},
			want: "agent run rate-limited",
		},
		{
			name: "generic failed run-end",
			e:    Event{Kind: EventRunEnd, Success: false},
			want: "agent run failed",
		},
	}
	for _, c := range cases {
		if got := renderTimelineEvent(c.e); got != c.want {
			t.Errorf("%s: renderTimelineEvent = %q, want %q", c.name, got, c.want)
		}
	}
}

// TestFormatTimelineWhen guards the compact UTC stamp (#1051): the year and
// seconds are dropped so the When column stays narrow on a phone, and the
// stamp stays in UTC regardless of the input location.
func TestFormatTimelineWhen(t *testing.T) {
	loc := time.FixedZone("UTC+2", 2*60*60)
	in := time.Date(2026, 7, 19, 5, 5, 31, 0, loc) // 03:05:31 UTC
	if got, want := formatTimelineWhen(in), "07-19 03:05"; got != want {
		t.Errorf("formatTimelineWhen = %q, want %q", got, want)
	}
}

func TestFormatTimelineDuration(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want string
	}{
		{500 * time.Millisecond, "1s"},
		{45 * time.Second, "45s"},
		{2 * time.Minute, "2m"},
		{2*time.Minute + 15*time.Second, "2m15s"},
		{45 * time.Minute, "45m"},
		{3 * time.Hour, "3h"},
		{3*time.Hour + 20*time.Minute, "3h20m"},
	}
	for _, c := range cases {
		if got := formatTimelineDuration(c.in); got != c.want {
			t.Errorf("formatTimelineDuration(%s) = %q, want %q", c.in, got, c.want)
		}
	}
}
