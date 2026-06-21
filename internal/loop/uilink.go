package loop

import "fmt"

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
