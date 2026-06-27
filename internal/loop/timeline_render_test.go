package loop

import (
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
	out := renderTimelineSection(sampleSegments())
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

func TestRenderTimelineSectionEmptyReturnsEmpty(t *testing.T) {
	if got := renderTimelineSection(nil); got != "" {
		t.Errorf("nil segs should render empty, got %q", got)
	}
}

func TestApplyTimelineSectionUpsertsAtBottom(t *testing.T) {
	const open = "<!-- agentloop:timeline -->"
	const close = "<!-- /agentloop:timeline -->"
	body := "Feature foo.\n\nDescription.\n"
	got := applyTimelineSection(body, sampleSegments())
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
	got := applyTimelineSection(body, sampleSegments())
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
	got := applyTimelineSection(body, nil)
	if strings.Contains(got, open) || strings.Contains(got, close) {
		t.Errorf("block should have been stripped: %q", got)
	}
	if !strings.Contains(got, "Feature.") {
		t.Errorf("original body should survive: %q", got)
	}
}

func TestApplyTimelineSectionIdempotent(t *testing.T) {
	body := "Feature.\n"
	first := applyTimelineSection(body, sampleSegments())
	second := applyTimelineSection(first, sampleSegments())
	if first != second {
		t.Errorf("re-applying the same segments should be byte-identical\nfirst:\n%q\nsecond:\n%q", first, second)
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
		{AgentRunning, "▶️ agent working"},
	}
	for _, c := range cases {
		if got := renderWaitReason(c.reason); got != c.want {
			t.Errorf("renderWaitReason(%q) = %q, want %q", c.reason, got, c.want)
		}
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
