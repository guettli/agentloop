package loop

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/config"
)

// RepoCheckReportLabel marks every issue the repo-check prompt files. It lives
// OUTSIDE the loop/ namespace on purpose: the report issue then travels through
// the loop/plan state machine, and a loop/* marker would both violate the
// single-loop-label-per-issue invariant and be stripped by withLoopLabel on the
// first transition. As a plain label it rides along untouched, so
// ListIssuesByLabel can find the whole readiness-report history regardless of
// where each report currently sits in the plan/code workflow.
const RepoCheckReportLabel = "repo-check-report"

// repoCheckReportLabelDesc is the description EnsureLabel gives the marker label
// the first time a repo files a readiness report.
const repoCheckReportLabelDesc = "A repo-readiness report filed by agentloop's repo-check prompt."

// repoCheckQueueLabel is added to every report issue so the planner picks up the
// gaps it describes. It is the plan prompt's input label, written as a literal
// to match triage.md's queue route.
const repoCheckQueueLabel = config.LabelNamespace + "plan"

// repoCheckTitlePrefix opens every report issue's title; a timestamp derived
// from the run id is appended so successive reports are distinguishable and
// sortable.
const repoCheckTitlePrefix = "Repo readiness check"

// fileRepoCheckReport publishes a repo-check run's final message (report) as a
// fresh tracking issue and chains it to the previous readiness report. It is
// the ReportIssue-prompt counterpart of postResult: instead of commenting on or
// updating the triggering issue, the report becomes its own issue.
//
// The whole operation is idempotent, keyed on runID: a report already carrying
// this run's hidden marker means a previous finishOne for this same run already
// filed it (e.g. the loop crashed after CreateIssue but before cleanup), so the
// call is a no-op. New report -> new issue labelled RepoCheckReportLabel +
// loop/plan, linked back to its predecessor, with a forward-link comment on the
// predecessor and a pointer comment on the triggering issue.
//
// trigger is the issue number the repo-check ran on (re-armed each run); it gets
// a one-line pointer to the report so the trigger accumulates a run history.
func (r *Runner) fileRepoCheckReport(ctx context.Context, trigger int, report, runID string) error {
	marker := repoCheckRunMarker(runID)

	existing, err := r.Tracker.ListIssuesByLabel(ctx, RepoCheckReportLabel, false /* all states */)
	if err != nil {
		return fmt.Errorf("list repo-check reports: %w", err)
	}
	for _, iss := range existing {
		if strings.Contains(iss.Body, marker) {
			// This run's report already exists — a re-entrant finishOne
			// after a crash. Do nothing so we never file a duplicate.
			return nil
		}
	}

	// The previous report is the highest-numbered existing one. The new
	// report links back to it; after creation the predecessor links forward.
	prev := latestReportNumber(existing)

	if err := r.Tracker.EnsureLabel(ctx, RepoCheckReportLabel, repoCheckReportLabelDesc); err != nil {
		return fmt.Errorf("ensure %s label: %w", RepoCheckReportLabel, err)
	}

	created, err := r.Tracker.CreateIssue(ctx,
		repoCheckTitle(runID),
		repoCheckReportBody(marker, report, prev),
		[]string{RepoCheckReportLabel, repoCheckQueueLabel})
	if err != nil {
		return fmt.Errorf("create repo-check report issue: %w", err)
	}
	slog.InfoContext(ctx, "repo-check: filed readiness report",
		"component", "loop", "loop", r.Repo.Name, "issue", created.Number, "prev", prev, "trigger", trigger)

	// Forward-link the predecessor and point the trigger at the fresh report.
	// Both are best effort: the report is already filed and is the deliverable,
	// so a failed follow-up comment must not fail the run — the back-link on
	// the report itself still records the chain.
	if prev > 0 {
		note := fmt.Sprintf("➡️ Superseded by the next readiness check: #%d", created.Number)
		if err := r.Tracker.CreateComment(ctx, prev, note); err != nil {
			slog.WarnContext(ctx, "repo-check: could not forward-link previous report",
				"component", "loop", "loop", r.Repo.Name, "prev", prev, "new", created.Number, "err", err.Error())
		}
	}
	pointer := fmt.Sprintf("agentloop filed the readiness report as #%d.", created.Number)
	if err := r.Tracker.CreateComment(ctx, trigger, pointer); err != nil {
		slog.WarnContext(ctx, "repo-check: could not point trigger issue at report",
			"component", "loop", "loop", r.Repo.Name, "trigger", trigger, "new", created.Number, "err", err.Error())
	}
	return nil
}

// repoCheckRunMarker is the hidden, per-run idempotency key embedded in every
// report issue body. runID is the run directory basename (run-<ts>), unique per
// run, so a re-entrant finishOne recognises a report it already filed.
func repoCheckRunMarker(runID string) string {
	return fmt.Sprintf("<!-- repo-check-run: %s -->", runID)
}

// repoCheckReportBody assembles the report issue body: the idempotency marker,
// the agent's report verbatim, and a back-link to the previous report when one
// exists.
func repoCheckReportBody(marker, report string, prev int) string {
	var b strings.Builder
	b.WriteString(marker)
	b.WriteString("\n\n")
	b.WriteString(strings.TrimSpace(report))
	if prev > 0 {
		fmt.Fprintf(&b, "\n\n---\n_Previous readiness check: #%d_", prev)
	}
	b.WriteString("\n")
	return b.String()
}

// latestReportNumber returns the highest issue number among the report issues,
// i.e. the most recent readiness report, or 0 when there is none yet.
func latestReportNumber(issues []forges.Issue) int {
	max := 0
	for _, iss := range issues {
		if iss.Number > max {
			max = iss.Number
		}
	}
	return max
}

// repoCheckTitle derives a human-readable, sortable title from the run id
// (run-<ts>). It is deterministic — no wall clock — so a re-filed run keeps the
// same title. On an unparseable id it falls back to the raw stamp rather than
// failing.
func repoCheckTitle(runID string) string {
	stamp := strings.TrimSuffix(strings.TrimPrefix(runID, "run-"), "Z")
	if t, err := time.Parse("20060102T150405.000000000", stamp); err == nil {
		return fmt.Sprintf("%s — %s UTC", repoCheckTitlePrefix, t.Format("2006-01-02 15:04:05"))
	}
	return fmt.Sprintf("%s — %s", repoCheckTitlePrefix, strings.TrimPrefix(runID, "run-"))
}
