package loop

import (
	"fmt"
	"strings"
	"time"
)

// timelineMarker delimits the agentloop-managed section that renders the
// per-issue timeline (see Segment / BuildTimeline). The marker is shared
// across all prompts because the timeline is a property of the issue, not of
// any specific prompt — same reasoning as waitingMarker (see waiting.go).
const timelineMarker = "agentloop:timeline"

// timelineOngoingDuration is the placeholder rendered in the Duration column
// for the trailing segment of an open issue. That segment ends at "now", so
// its real duration grows on every poll; persisting the live value churned
// the issue body and triggered a PATCH + a forced re-GET every tick — ~45% of
// all forge API traffic (#665). The Web UI shows the live elapsed time
// instead, recomputed from the raw segments.
const timelineOngoingDuration = "ongoing"

// timelineMaxRows caps how many segment rows the timeline table renders. A
// stuck retry loop can accumulate hundreds of segments (issue #1177 saw a
// 108-row table), bloating the issue body every tick. When there are more than
// this many segments, only the most recent timelineMaxRows are rendered and a
// single "+K earlier events" collapse row stands in for the rest. The
// <summary> still reports the true total so nothing looks lost. The cap only
// hides the OLDEST (completed, therefore stable) segments, so it never
// reintroduces the per-tick churn #665 guards against.
const timelineMaxRows = 20

// renderTimelineSection returns the markdown body for the
// "<!-- agentloop:timeline -->" block. The block is a <details> element so
// the timeline stays collapsed by default — the issue still leads with the
// user description, and the timeline is one click away (issue #502).
//
// openTrailing marks that segs comes from an open issue, whose last segment
// runs up to "now": its Duration cell is rendered as a stable placeholder
// (timelineOngoingDuration) so a mere clock tick never rewrites the body
// (#665). Completed segments always show their real duration.
//
// loopName / number identify the issue so the timeline can link back into the
// AgentLoop UI (issue #1326): each agent-run row deep-links to that run's view
// and the "+K earlier events" collapse row deep-links to the issue page, whose
// timeline strip renders the full (uncapped) history the table had to hide.
//
// An empty segs returns "", which applyTimelineSection translates into
// "remove the block": an issue with no recorded history should not display
// an empty table.
func renderTimelineSection(segs []Segment, openTrailing bool, loopName string, number int) string {
	if len(segs) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("<details>\n")
	sb.WriteString("<summary>⏱ Timeline (")
	fmt.Fprintf(&sb, "%d step", len(segs))
	if len(segs) != 1 {
		sb.WriteString("s")
	}
	sb.WriteString(")</summary>\n\n")
	sb.WriteString("| When | Event | Duration | Waiting on |\n")
	sb.WriteString("|------|-------|----------|------------|\n")
	// Cap the table to the last timelineMaxRows segments. A single collapse
	// row stands in for the older ones so a stuck retry loop cannot grow the
	// body without bound (#1177). The hidden segments are the oldest, which
	// are always completed and therefore stable — no #665 churn.
	start := 0
	if len(segs) > timelineMaxRows {
		start = len(segs) - timelineMaxRows
		suffix := "s"
		if start == 1 {
			suffix = ""
		}
		// The collapsed rows are not lost — the Web UI's timeline strip renders
		// the full history — so the row links to the issue page where a reader
		// can see everything (issue #1326).
		fmt.Fprintf(&sb, "| … | [+%d earlier event%s](%s) | | |\n",
			start, suffix, issueUIURL(loopName, number))
	}
	for i := start; i < len(segs); i++ {
		s := segs[i]
		dur := formatTimelineDuration(s.Duration())
		if openTrailing && i == len(segs)-1 {
			dur = timelineOngoingDuration
		}
		fmt.Fprintf(&sb, "| %s | %s | %s | %s |\n",
			formatTimelineWhen(s.From),
			renderTimelineEvent(s.FromEvent, loopName, number),
			dur,
			renderWaitReason(s.Reason),
		)
	}
	sb.WriteString("\n</details>")
	return sb.String()
}

// applyTimelineSection upserts (or removes) the agentloop:timeline block on
// body. Empty segs removes the block; otherwise it is appended at the bottom
// of body via appendManagedSection, alongside the other appended blocks
// (waiting, summary). openTrailing is forwarded to renderTimelineSection so an
// open issue's live trailing segment does not churn the body (#665).
func applyTimelineSection(body string, segs []Segment, openTrailing bool, loopName string, number int) string {
	if len(segs) == 0 {
		return stripManagedSection(body, timelineMarker)
	}
	return appendManagedSection(body, timelineMarker, renderTimelineSection(segs, openTrailing, loopName, number))
}

// formatTimelineWhen renders a segment start as a compact UTC stamp. The year
// and seconds are dropped (#1051): the table is read at a glance, so month-day
// and hour-minute is enough, and the narrower column stops the table from
// overflowing on a phone. Segment starts are fixed points in time (not "now"),
// so trimming precision here does not reintroduce the per-tick body churn #665
// guards against.
func formatTimelineWhen(t time.Time) string {
	return t.UTC().Format("01-02 15:04")
}

// formatTimelineDuration renders a duration as the closest human-readable
// unit. Sub-minute durations (interactive label flips, fast retries) collapse
// to seconds; multi-hour stretches collapse to hours so a long CI gate does
// not blow up the column width with stray seconds.
func formatTimelineDuration(d time.Duration) string {
	d = d.Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		// Minutes + seconds — useful for a few-minute backoff where the
		// seconds carry real information.
		mins := int(d / time.Minute)
		secs := int((d % time.Minute) / time.Second)
		if secs == 0 {
			return fmt.Sprintf("%dm", mins)
		}
		return fmt.Sprintf("%dm%ds", mins, secs)
	}
	hours := int(d / time.Hour)
	mins := int((d % time.Hour) / time.Minute)
	if mins == 0 {
		return fmt.Sprintf("%dh", hours)
	}
	return fmt.Sprintf("%dh%dm", hours, mins)
}

// renderTimelineEvent picks a one-line description of the headline event for
// a segment. It is the only place that maps an Event to its human form so
// the SPA can mirror the same wording when it renders its own timeline.
//
// Agent-run rows are wrapped in a deep-link to that run's view in the
// AgentLoop UI (issue #1326), so a reader can jump from the row straight to
// the transcript / stderr / worker-pod log for that run. loopName / number
// identify the issue the run belongs to.
func renderTimelineEvent(e Event, loopName string, number int) string {
	switch e.Kind {
	case EventLabelAdded:
		if e.Label == "" {
			return "issue opened"
		}
		return "label `" + e.Label + "` set"
	case EventLabelRemoved:
		if e.Label == "" {
			return "label removed"
		}
		return "label `" + e.Label + "` cleared"
	case EventRunStart:
		return linkRunEvent("agent run started", e, loopName, number)
	case EventRunEnd:
		if e.Success {
			return linkRunEvent("agent run succeeded", e, loopName, number)
		}
		if e.RateLimited {
			return linkRunEvent("agent run rate-limited", e, loopName, number)
		}
		return linkRunEvent("agent run failed", e, loopName, number)
	case EventIssueClosed:
		return "issue closed"
	}
	return "?"
}

// linkRunEvent wraps a run event's label in a markdown deep-link to that run's
// page in the AgentLoop UI (issue #1326). Runs recorded before RunName was
// captured (older on-disk runs, or the synthetic terminator event) carry no
// run name and render the bare label unchanged.
func linkRunEvent(label string, e Event, loopName string, number int) string {
	if e.RunName == "" {
		return label
	}
	return renderRunUILink(label, loopName, number, e.RunName)
}

// renderWaitReason maps a WaitReason to its Markdown chip. The chip is a
// short emoji + text combo so the table reads at a glance even without CSS;
// the Web UI uses the bare reason string and applies its own styling.
//
// Every idle reason leads with 💤 so a reader can tell at a glance which rows
// are passive (the issue is parked, somebody else has to move) versus active
// (an agent run is in flight). Only AgentRunning keeps an action glyph.
func renderWaitReason(r WaitReason) string {
	switch r {
	case WaitForDecision:
		return "💤 waiting for human"
	case WaitForAgent:
		return "💤 waiting for agent"
	case WaitForCI:
		return "🟡 CI"
	case AgentRanOk:
		return "✅ agent ran"
	case AgentRanFailed:
		return "❌ agent failed"
	case AgentRanRateLimited:
		return "⏳ rate-limited"
	case AgentRunning:
		return "▶️ agent working"
	}
	return string(r)
}
