package loop

import (
	"fmt"
	"path/filepath"
	"strings"
)

// uiLinkMarker delimits the agentloop-managed section that links a Gitea/
// GitHub issue or PR to its AgentLoop web UI. The marker is shared between
// issues and PRs because the link is keyed on the loop name and issue number
// — properties of the issue itself, not of any specific prompt.
const uiLinkMarker = "agentloop:ui-link"

// UILinkBaseURL is the public AgentLoop web UI. The deep-link path uses the
// SPA's History API routing (/issues/{loop}/{number}); the router still
// redirects legacy /#/... bookmarks to the clean URL so old comments keep
// working (see frontend/src/lib/router.ts).
//
// Exported so internal/webui can build absolute attachment URLs against the
// same public base the forge-facing UI links use (issue #1318) — a single
// source of truth for "where AgentLoop is reachable from the outside".
const UILinkBaseURL = "https://agentloop.thomas-guettler.de"

// uiLinkBaseURL is the unexported alias kept so the rest of internal/loop reads
// the same constant without churn.
const uiLinkBaseURL = UILinkBaseURL

// issueUIURL is the deep-link to an issue's per-issue view in the AgentLoop
// SPA: /issues/{loop}/{number}. It is the single source of truth for that path
// so every "jump into the UI" link (the ui-link block, the timeline links) is
// built the same way.
func issueUIURL(loopName string, number int) string {
	return fmt.Sprintf("%s/issues/%s/%d", uiLinkBaseURL, loopName, number)
}

// runUIURL is the deep-link to one specific run's view in the AgentLoop SPA:
// /issues/{loop}/{number}/runs/{run}.
func runUIURL(loopName string, number int, runName string) string {
	return fmt.Sprintf("%s/runs/%s", issueUIURL(loopName, number), runName)
}

// renderUILinkSection returns the markdown for the AgentLoop UI link block:
// a single "Open in AgentLoop UI" link to the deep-link in the SPA so a
// developer reading the issue or PR description in the forge can jump
// straight to the agent's per-issue view.
func renderUILinkSection(loopName string, number int) string {
	return fmt.Sprintf("[Open in AgentLoop UI](%s)", issueUIURL(loopName, number))
}

// renderRunUILink returns a markdown link to one specific run's view in the
// AgentLoop web UI: /issues/{loop}/{number}/runs/{run}. The resume comments
// use it so a reader can jump straight to the run that just failed and the
// fresh run agentloop launched to recover (issue #587).
func renderRunUILink(label, loopName string, number int, runName string) string {
	return fmt.Sprintf("[%s](%s)", label, runUIURL(loopName, number, runName))
}

// appendRunLinks appends "old run" / "new run" deep-links to a resume comment
// so a reader can open both the run that produced the state being resumed and
// the fresh run agentloop launched to recover (issue #587).
//
// prevName is the bare directory name (filepath.Base of the run dir) of the
// run that produced the resumed-from state — "" when there is no prior run, in
// which case only the new-run link is emitted. currName is the freshly created
// run's directory name; when it is "" (no new run was created) the note is
// returned unchanged.
func (r *Runner) appendRunLinks(note, prevName, currName string, number int) string {
	if currName == "" {
		return note
	}
	var b strings.Builder
	b.WriteString(note)
	b.WriteString("\n")
	if prevName != "" {
		b.WriteString("\n- " + renderRunUILink("old run", r.Repo.Name, number, prevName))
	}
	b.WriteString("\n- " + renderRunUILink("new run", r.Repo.Name, number, currName))
	return b.String()
}

// escalationUILink returns a markdown link operators can follow from an
// escalation comment to the AgentLoop web UI page that shows the detailed
// output of the failure (issue #703). When a per-issue run directory exists
// it deep-links the failing run (/issues/{loop}/{number}/runs/{run}) — that
// page renders the transcript, stderr tail and any captured worker-pod log.
// Otherwise it falls back to the issue-level page (/issues/{loop}/{number}) —
// used for escalations that happen before any run exists (multi-label
// quarantine, automerge budget exhaustion, CI-gate PR-closed, ...).
func (r *Runner) escalationUILink(number int) string {
	if runDir, ok, _ := r.store(number).LatestRunDir(); ok {
		return renderRunUILink("View detailed output in AgentLoop UI",
			r.Repo.Name, number, filepath.Base(runDir))
	}
	return renderUILinkSection(r.Repo.Name, number)
}

// withEscalationUILink ensures note ends with a link into the AgentLoop web UI
// so every NeedSupervisor comment carries a jump to the page with the detailed
// output (issue #703). Idempotent: if note already contains a link into the
// same issue's Web UI (because a caller ran appendRunLinks first, or the note
// was built from another wrapped note), no second copy is added. The match is
// by URL prefix so the older per-run bullet form
// ("- [new run](.../runs/...)") counts too.
func (r *Runner) withEscalationUILink(note string, number int) string {
	prefix := fmt.Sprintf("%s/issues/%s/%d", uiLinkBaseURL, r.Repo.Name, number)
	if strings.Contains(note, prefix) {
		return note
	}
	trimmed := strings.TrimRight(note, "\n")
	return trimmed + "\n\n" + r.escalationUILink(number)
}

// EscalationReason reports whether body is an agentloop NeedSupervisor
// escalation comment — one carrying the stable restart footer that
// failWithLabels appends to every escalation (see withRestartFooter) — and if
// so returns the human-facing failure reason with the appended footer and the
// AgentLoop UI links (the "View detailed output" link and the old/new run
// bullets) stripped. The Web UI uses it to surface *why* an issue was escalated
// at the top of the issue page without re-deriving the marker wording
// (issue #1317). ok is false for any comment that is not an escalation comment.
func EscalationReason(body string) (reason string, ok bool) {
	if !strings.Contains(body, restartFooter) {
		return "", false
	}
	var kept []string
	for _, line := range strings.Split(body, "\n") {
		// Drop the restart footer and every appended AgentLoop UI link: the
		// "View detailed output" link and the old/new run bullets all point
		// into uiLinkBaseURL, so a single base-URL match strips them all.
		if strings.Contains(line, restartFooter) || strings.Contains(line, uiLinkBaseURL) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n")), true
}
