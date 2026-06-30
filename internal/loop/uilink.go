package loop

import (
	"fmt"
	"strings"
)

// uiLinkMarker delimits the agentloop-managed section that links a Gitea/
// GitHub issue or PR to its AgentLoop web UI. The marker is shared between
// issues and PRs because the link is keyed on the loop name and issue number
// — properties of the issue itself, not of any specific prompt.
const uiLinkMarker = "agentloop:ui-link"

// uiLinkBaseURL is the public AgentLoop web UI. The deep-link path is hash-
// routed (/#/issues/{loop}/{number}) so the same SPA build resolves the URL
// without a server-side redirect.
const uiLinkBaseURL = "https://agentloop.thomas-guettler.de"

// renderUILinkSection returns the markdown for the AgentLoop UI link block:
// a single "Open in AgentLoop UI" link to the deep-link in the SPA so a
// developer reading the issue or PR description in the forge can jump
// straight to the agent's per-issue view.
func renderUILinkSection(loopName string, number int) string {
	return fmt.Sprintf("[Open in AgentLoop UI](%s/#/issues/%s/%d)", uiLinkBaseURL, loopName, number)
}

// renderRunUILink returns a markdown link to one specific run's view in the
// AgentLoop web UI: /#/issues/{loop}/{number}/runs/{run}. The resume comments
// use it so a reader can jump straight to the run that just failed and the
// fresh run agentloop launched to recover (issue #587). The SPA route for
// /runs/{run} is forward-compatible — the URL is well-formed even before the
// SPA grows a dedicated view, the same precedent as the existing /plan-diff
// deep-link.
func renderRunUILink(label, loopName string, number int, runName string) string {
	return fmt.Sprintf("[%s](%s/#/issues/%s/%d/runs/%s)", label, uiLinkBaseURL, loopName, number, runName)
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
		b.WriteString("\n- " + renderRunUILink("old run", r.Loop.Name, number, prevName))
	}
	b.WriteString("\n- " + renderRunUILink("new run", r.Loop.Name, number, currName))
	return b.String()
}
