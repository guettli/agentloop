package loop

import (
	"encoding/json"
	"fmt"
	"strings"
)

// runStatusMarker delimits the agentloop-managed section that renders the
// coalesced "run status" ledger: the transient retry/infra lifecycle notes
// (restart, infra retry, timeout resume, CI-fix, PR-feedback, orphan reap, …)
// that agentloop used to post as a fresh comment per event. A stuck retry loop
// left one comment per failure forever — issue #1177 saw seven status comments
// pile up on a single issue in a few hours. The ledger coalesces them into one
// self-updating body section instead, so K failures leave K counted lines in
// one block rather than K comments. Like waitingMarker / timelineMarker the
// section is a property of the issue, not of any specific prompt.
const runStatusMarker = "agentloop:runstatus"

// runStatusKey is the per-issue meta key holding the JSON-encoded run-status
// ledger ([]runStatusEntry). It is cleared on a terminal transition (cleanup)
// and on orphan drop so a healthy issue shows no stale status block.
const runStatusKey = "runstatus"

// maxRunStatusEntries bounds the ledger to the most recent distinct event
// kinds. Each signature collapses to a single entry (see postRunStatus), so
// this is already bounded by the number of transient event kinds; the cap is a
// belt-and-braces guard so a future new signature cannot grow the block.
const maxRunStatusEntries = 6

// runStatusEntry is one coalesced transient event. Signature identifies the
// event kind (restart, infra, timeout, …) so repeats of the same kind update
// this entry in place instead of appending a new one. Text is the fully
// rendered note (including the "(attempt N/M)" counter and appendRunLinks
// deep-links); Count is how many times this signature has been posted.
type runStatusEntry struct {
	Signature string `json:"signature"`
	Text      string `json:"text"`
	Count     int    `json:"count"`
}

// Run-status signatures. One per transient event kind so a repeat of the same
// kind coalesces onto its existing ledger entry (Part C dedup).
const (
	runStatusSigRestart     = "restart"
	runStatusSigIssueUpdate = "issue-update"
	runStatusSigInfra       = "infra"
	runStatusSigTimeout     = "timeout"
	runStatusSigOOM         = "oom"
	runStatusSigCapacity    = "capacity"
	runStatusSigCIFix       = "ci-fix"
	runStatusSigPRFeedback  = "pr-feedback"
	runStatusSigOrphan      = "orphan"
)

// renderRunStatusSection returns the markdown body for the
// "<!-- agentloop:runstatus -->" block. Like the timeline it is a collapsed
// <details> element so the issue still leads with the user description. Entries
// are rendered most-recent-first; a signature seen more than once carries an
// "occurred ×N" tag so a reader can see the failure repeated without a wall of
// duplicate comments. An empty ledger returns "", which applyRunStatusSection
// translates into "remove the block".
//
// The output is a pure function of entries, which only change when a real
// transient event is posted (postRunStatus). A plain wait-state tick never
// rewrites this block, so it cannot reintroduce the per-tick body churn #665
// guards against.
func renderRunStatusSection(entries []runStatusEntry) string {
	if len(entries) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("<details>\n")
	sb.WriteString("<summary>🔁 Run status (latest transient event")
	if len(entries) > 1 {
		fmt.Fprintf(&sb, " + %d earlier", len(entries)-1)
	}
	sb.WriteString(")</summary>\n\n")
	for i, e := range entries {
		if i > 0 {
			sb.WriteString("\n---\n\n")
		}
		sb.WriteString(strings.TrimRight(e.Text, "\n"))
		if e.Count > 1 {
			fmt.Fprintf(&sb, "\n\n_(occurred ×%d)_", e.Count)
		}
		sb.WriteString("\n")
	}
	sb.WriteString("\n</details>")
	return sb.String()
}

// applyRunStatusSection upserts (or removes) the agentloop:runstatus block on
// body. An empty ledger removes the block; otherwise it is appended via
// appendManagedSection, mirroring applyTimelineSection, so it settles as a
// collapsed block at the bottom of the issue alongside the timeline. An
// existing block is replaced in place, preserving any position a maintainer
// moved it to.
func applyRunStatusSection(body string, entries []runStatusEntry) string {
	if len(entries) == 0 {
		return stripManagedSection(body, runStatusMarker)
	}
	return appendManagedSection(body, runStatusMarker, renderRunStatusSection(entries))
}

// loadRunStatus reads the per-issue run-status ledger. It is best-effort: a
// missing, empty or corrupt file yields an empty ledger so a decode error can
// never blank the surrounding body blocks.
func (r *Runner) loadRunStatus(n int) []runStatusEntry {
	raw, ok, err := r.store(n).Get(runStatusKey)
	if err != nil || !ok || raw == "" {
		return nil
	}
	var entries []runStatusEntry
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil
	}
	return entries
}

// saveRunStatus persists the ledger, deleting the key entirely when the ledger
// is empty so a cleared ledger leaves no file behind.
func (r *Runner) saveRunStatus(n int, entries []runStatusEntry) error {
	if len(entries) == 0 {
		return r.store(n).Delete(runStatusKey)
	}
	b, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	return r.store(n).Set(runStatusKey, string(b))
}

// clearRunStatus drops the ledger so a healthy issue (one that reached a
// terminal transition, or whose orphan was dropped) shows no stale run-status
// block on the next wait-state sweep. Best-effort: a delete failure must not
// flip a finished run's outcome.
func (r *Runner) clearRunStatus(n int) {
	_ = r.store(n).Delete(runStatusKey)
}

// postRunStatus records one transient status note into issue n's run-status
// ledger, replacing the fresh-comment-per-event pattern that let a stuck retry
// loop spam the issue (#1177). It coalesces by signature: if the ledger already
// carries an entry for signature its Text is refreshed, its Count bumped and it
// is moved to the front (most recent); otherwise a new entry is prepended. The
// ledger is capped at maxRunStatusEntries. The rendered block is written into
// the issue body by the syncTimelineSection pass that every caller triggers via
// refreshAndSummarize immediately after — one idempotent PATCH, no new comment.
func (r *Runner) postRunStatus(n int, signature, note string) error {
	entries := r.loadRunStatus(n)
	updated := false
	for i := range entries {
		if entries[i].Signature == signature {
			e := entries[i]
			e.Text = note
			e.Count++
			entries = append(entries[:i], entries[i+1:]...)
			entries = append([]runStatusEntry{e}, entries...)
			updated = true
			break
		}
	}
	if !updated {
		entries = append([]runStatusEntry{{Signature: signature, Text: note, Count: 1}}, entries...)
	}
	if len(entries) > maxRunStatusEntries {
		entries = entries[:maxRunStatusEntries]
	}
	return r.saveRunStatus(n, entries)
}
