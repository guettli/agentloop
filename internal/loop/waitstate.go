package loop

// waitStateMarker delimits the agentloop-managed section that pins a
// one-line "current wait state" note to the TOP of an issue body (#537).
// The note mirrors the chip the timeline table shows on its trailing row,
// so a reader sees what the issue is waiting on without having to expand
// the collapsed timeline block at the bottom.
//
// Shared rendering: the chip is produced by renderWaitReason in
// timeline_render.go — the same function the timeline table uses — so the
// vocabulary and icons cannot drift between the two views.
const waitStateMarker = "agentloop:waitstate"

// renderWaitStateNote returns the markdown body for the
// "<!-- agentloop:waitstate -->" block, or "" when there is no segment
// to summarise (in which case applyWaitStateNote strips the block).
//
// `waitingOnDeps` lets the caller specialise the generic WaitForAgent chip
// when the issue is parked because of an unmet "Depends on" — the
// agentloop:waiting block (renderWaitingSection in waiting.go) carries the
// detailed dependency list; the top-of-issue note just labels the wait so
// the two stay in lockstep without the timeline classifier having to learn
// about cross-issue state.
func renderWaitStateNote(segs []Segment, waitingOnDeps bool) string {
	if len(segs) == 0 {
		return ""
	}
	last := segs[len(segs)-1]
	chip := renderWaitReason(last.Reason)
	if waitingOnDeps && last.Reason == WaitForAgent {
		chip = "💤 waiting for depends-on issue"
	}
	return "**Current state:** " + chip
}

// applyWaitStateNote upserts (or removes) the agentloop:waitstate block on
// body. Empty segs removes the block; otherwise the block is inserted at
// the TOP via prependManagedSection so the note sits above the issue's
// own description — matching the prepend convention used by the plan
// block.
//
// The lighter "agentloop:seen" acknowledgement (#539) is stripped in the
// same write whenever a real wait state is being upserted: the wait-state
// note is the richer message, so leaving the bare "received" line behind
// would just stutter the same Current-state line twice in the body.
func applyWaitStateNote(body string, segs []Segment, waitingOnDeps bool) string {
	if len(segs) == 0 {
		return stripManagedSection(body, waitStateMarker)
	}
	body = stripManagedSection(body, seenMarker)
	return prependManagedSection(body, waitStateMarker, renderWaitStateNote(segs, waitingOnDeps))
}
