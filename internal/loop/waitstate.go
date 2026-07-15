package loop

import (
	"fmt"
	"strings"
)

// waitStateMarker delimits the agentloop-managed section that pins a
// one-line "current wait state" note to the TOP of an issue body (#537,
// #591). The note mirrors the chip the timeline table shows on its trailing
// row, so a reader sees what the issue is waiting on without having to expand
// the collapsed timeline block at the bottom.
//
// Contract (#591): on an open issue this block ALWAYS exists and ALWAYS sits
// at the very top of the body. The chip text is re-derived from the timeline
// every tick, so the "Current state:" line cannot drift away from reality.
//
// Shared rendering: the chip is produced by renderWaitReason in
// timeline_render.go — the same function the timeline table uses — so the
// vocabulary and icons cannot drift between the two views.
const waitStateMarker = "agentloop:waitstate"

// seenMarker is the legacy marker of the separate "received, queued"
// acknowledgement block (#539). That split block is gone (#591) — its job is
// now done by the empty-segment branch of renderWaitStateNote — but the
// constant is retained so applyWaitStateNote can evict any leftover block
// from a body written before the rollout.
const seenMarker = "agentloop:seen"

// renderWaitStateNote returns the markdown body for the
// "<!-- agentloop:waitstate -->" block. It ALWAYS returns a non-empty chip so
// every issue carries a single, accurate "Current state:" line (#591):
//
//   - A closed issue renders the terminal "closed" chip. Nobody is waiting on
//     a closed issue, so the live wait vocabulary (renderWaitReason) would be
//     misleading.
//   - An open issue whose author is not in the configured usernames /
//     botUsernames allowlist renders a "won't process" note that names the
//     author as the reason (#872): agentloop skips the issue outright, so a
//     comment about a missing loop/* label would be misleading — a label
//     added later would not change the author verdict.
//   - An open issue with no classified segment yet and no loop/* label
//     renders a "won't process" note (#625): agentloop only processes issues
//     that carry a loop/* label, so the reporter needs to see that a human
//     still has to classify the issue before anything happens.
//   - An open issue with no classified segment yet but a loop/* label
//     already set falls back to the "received, queued" acknowledgement — a
//     defensive fallback for the brief window where the label is on but the
//     timeline hasn't been rebuilt yet.
//   - Otherwise the timeline-derived chip (renderWaitReason) wins.
//
// `waitingDeps` lets the caller specialise the generic WaitForAgent chip
// when the issue is parked because of an unmet "Depends on" — the
// agentloop:waiting block (renderWaitingSection in waiting.go) carries the
// detailed dependency list; the top-of-issue note names the same issues so
// the reader can click straight through to what is blocking this one. On
// GitHub a bare "#N" reference in an issue body is auto-linked to the
// referenced issue, which is why we emit "#N" tokens rather than explicit
// markdown links: it keeps the wording readable in the raw source and works
// without knowing the repository URL.
func renderWaitStateNote(segs []Segment, waitingDeps []int, open, hasLoopLabel, authorAllowed bool) string {
	if !open {
		return "**Current state:** ✅ closed"
	}
	if !authorAllowed {
		return "**Current state:** ⚠️ AgentLoop won't process this issue because its author is not in the `usernames` allowlist."
	}
	if len(segs) == 0 {
		if !hasLoopLabel {
			return "**Current state:** ⚠️ AgentLoop won't process this issue because it has no `loop/…` label."
		}
		return "**Current state:** 👀 AgentLoop received this issue and queued it for processing."
	}
	last := segs[len(segs)-1]
	chip := renderWaitReason(last.Reason)
	if len(waitingDeps) > 0 && last.Reason == WaitForAgent {
		chip = "💤 waiting for depends-on " + formatDependsOnRefs(waitingDeps)
	}
	return "**Current state:** " + chip
}

// formatDependsOnRefs renders the trailing "issue #N" / "issues #A, #B"
// fragment of the depends-on chip. The issue numbers arrive already sorted
// and deduplicated from parseWaitingSectionDeps; a bare "#N" is enough for
// the forge to auto-link to the referenced issue.
func formatDependsOnRefs(deps []int) string {
	if len(deps) == 1 {
		return fmt.Sprintf("issue #%d", deps[0])
	}
	refs := make([]string, len(deps))
	for i, n := range deps {
		refs[i] = fmt.Sprintf("#%d", n)
	}
	return "issues " + strings.Join(refs, ", ")
}

// applyWaitStateNote upserts the agentloop:waitstate block at the very TOP of
// body and returns the new body. The block is never stripped: per the #591
// contract every issue carries the "Current state:" line, so renderWaitStateNote
// always yields a chip and the block is always present.
//
// forceTopManagedSection (not prependManagedSection) is used so the block
// migrates to offset 0 even when an earlier tick wrote another managed block
// — the UI-link block is the common case — above it. The maintainer asked for
// the line at the very top of every issue (#591).
//
// Any leftover agentloop:seen block from before the #591 rollout is stripped
// in the same write so a reader never sees two "Current state:" lines.
func applyWaitStateNote(body string, segs []Segment, waitingDeps []int, open, hasLoopLabel, authorAllowed bool) string {
	body = stripManagedSection(body, seenMarker)
	return forceTopManagedSection(body, waitStateMarker, renderWaitStateNote(segs, waitingDeps, open, hasLoopLabel, authorAllowed))
}
