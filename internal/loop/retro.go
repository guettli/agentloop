package loop

import "github.com/guettli/agentloop/internal/config"

// RetroReportLabel marks every issue the retro prompt files. Like
// RepoCheckReportLabel it lives OUTSIDE the loop/ namespace so it survives the
// loop/* transitions the report travels through under the planner, and so
// ListIssuesByLabel can find the whole retro history regardless of where each
// report currently sits in the plan/code workflow.
const RetroReportLabel = "retro-report"

// retroReportLabelDesc is the description EnsureLabel gives the retro marker
// label the first time a repo files a retro report.
const retroReportLabelDesc = "A harness-improvement report filed by agentloop's retro prompt."

// retroReportKey and retroLinkedKey are the retro counterparts of the repo-check
// meta keys (see repoCheckReportKey): they make retro report filing durable and
// idempotent across a fresh worker Pod.
const retroReportKey = "retro-report"
const retroLinkedKey = "retro-linked"

// retroReportSpec is the reportSpec for the built-in retro prompt. It mirrors
// repoCheckReportSpec but keeps a separate marker label, title and report chain
// so retro reports and readiness reports never link to one another. Both file
// under loop/plan so the planner turns the harness gaps each surfaces into work.
var retroReportSpec = reportSpec{
	promptName:    "retro",
	markerLabel:   RetroReportLabel,
	markerDesc:    retroReportLabelDesc,
	queueLabel:    config.LabelNamespace + "plan",
	titlePrefix:   "AgentLoop retro",
	reportKey:     retroReportKey,
	linkedKey:     retroLinkedKey,
	runMarkerFmt:  "<!-- retro-run: %s -->",
	backlinkFmt:   "_Previous retro: #%d_",
	supersededFmt: "➡️ Superseded by the next retro: #%d",
	pointerFmt:    "agentloop filed the retro report as #%d.",
	logNoun:       "retro",
}
