package loop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	forges "github.com/git-pkgs/forge"
	"github.com/guettli/agentloop/internal/agent"
)

// summaryDelimiter introduced the legacy "Agentloop runs" markdown table that
// the loop appended to every issue body. The table has been retired in favour
// of the collapsed agentloop:timeline block (see timeline_render.go), but the
// delimiter constant is retained so cleanBody (snapshot.go) and
// syncIssueUILink still strip the trailing block from issue bodies that were
// written by older loop versions.
const summaryDelimiter = "\n\n---\n---\n"

// runStats is the minimal per-run sidecar persisted to run-stats.json under
// the per-run directory. Consumers:
//
//   - internal/loop/timeline_collect.go uses EndTime and Success to render the
//     collapsed agentloop:timeline block.
//   - internal/webui/data.go uses EndTime, InputTokens and OutputTokens to
//     drive the per-loop token-spent overview.
//
// Keep the JSON layout backwards-compatible: existing sidecars on disk decode
// into this struct without re-writing.
type runStats struct {
	EndTime      time.Time `json:"endTime"`
	InputTokens  int       `json:"inputTokens"`
	OutputTokens int       `json:"outputTokens"`
	Success      bool      `json:"success"`
}

// writeRunStats persists the per-run sidecar at runDir/run-stats.json. Errors
// are intentionally swallowed: a stats write failure must not flip the run's
// outcome.
func writeRunStats(runDir string, res agent.Result, success bool, now time.Time) {
	stats := runStats{
		EndTime:      now.UTC(),
		InputTokens:  res.InputTokens,
		OutputTokens: res.OutputTokens,
		Success:      success,
	}
	path := filepath.Join(runDir, "run-stats.json")
	if data, err := json.Marshal(stats); err == nil {
		_ = os.WriteFile(path, data, 0o644)
	}
}

// syncIssueUILink upserts the agentloop:ui-link block at the very top of the
// issue body so a reader of the forge issue can jump straight to the agent's
// per-issue view (issue #538). The same call also strips any legacy
// "<!-- agentloop-summary -->" block that older loop versions appended below
// the summaryDelimiter — the "Agentloop runs" markdown table has been
// superseded by the collapsed agentloop:timeline block, so the trailing
// content is removed gradually as each issue body is refreshed.
//
// Idempotent: a body that already carries the UI-link block at the top and no
// legacy summary content short-circuits without a forge write.
//
// The UI-link block is force-topped above the user's description and the plan
// block (#538), but the per-tick wait-state sweep (syncWaitStateForOpenIssues,
// #591) force-tops the agentloop:waitstate block above everything — including
// this one — so the final committed order is wait-state first, UI link second.
func (r *Runner) syncIssueUILink(ctx context.Context, issue forges.Issue) error {
	newBody := issue.Body
	if idx := strings.Index(newBody, summaryDelimiter); idx >= 0 {
		newBody = newBody[:idx]
	}
	newBody = forceTopManagedSection(newBody, uiLinkMarker, renderUILinkSection(r.Loop.Name, issue.Number))
	if newBody == issue.Body {
		return nil
	}
	return r.Tracker.UpdateIssueBody(ctx, issue.Number, newBody)
}
