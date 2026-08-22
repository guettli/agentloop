package loop

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/meta"
)

// RepoCheckReportLabel marks every issue the repo-check prompt files. It lives
// OUTSIDE the loop/ namespace on purpose: the report issue then travels through
// the loop/plan state machine, and a loop/* marker would both violate the
// single-loop-label-per-issue invariant and be stripped by withLoopLabel on the
// first transition. As a plain label it rides along untouched, so
// ListIssuesByLabel can find the whole readiness-report history regardless of
// where each report currently sits in the plan/code workflow.
//
// Mirror discoverability rides on the loop/plan* labels the report also carries
// (repo-check-report itself is intentionally not a cold-sync label): a report is
// always learned via loop/plan -> loop/plan-in-process -> loop/plan-done, and
// CreateIssue write-through keeps every report this daemon filed in the mirror.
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

// repoCheckReportKey and repoCheckLinkedKey are the per-trigger meta keys that
// make report filing durable and idempotent. They are FIXED names (not suffixed
// by run id) so cleanup can delete them without knowing the run, and their
// value carries the run id so a re-armed trigger running a fresh check does not
// mistake a previous run's report for its own:
//
//   - repoCheckReportKey holds "<runID>\n<reportIssueNumber>" once the report
//     for that run has been created.
//   - repoCheckLinkedKey holds "<runID>" once that report's back/forward links
//     have been posted.
//
// Keyed durably in the trigger's meta dir rather than in the report body,
// because the report carries loop/plan and the planner (updateIssueBody) later
// rewrites that body and drops any in-body marker — so the body cannot be the
// source of truth for "already filed" (see AGENTS.md: state must survive a
// fresh worker Pod). The in-body run marker is kept only as a secondary guard
// for the narrow case where the meta dir was wiped mid-flight.
const repoCheckReportKey = "repocheck-report"
const repoCheckLinkedKey = "repocheck-linked"

// fileRepoCheckReport publishes a repo-check run's final message (report) as a
// fresh tracking issue and chains it to the previous readiness report. It is
// the ReportIssue-prompt counterpart of postResult: instead of commenting on or
// updating the triggering issue, the report becomes its own issue.
//
// The whole operation is idempotent, keyed durably on runID: a report already
// recorded for this run (in the trigger's meta) means a previous finishOne for
// this same run already filed it (e.g. a later finishOne step failed and the
// tick retried), so it is not re-created. New report -> new issue labelled
// RepoCheckReportLabel + loop/plan, linked back to its predecessor, with a
// forward-link comment on the predecessor and a pointer comment on the trigger.
//
// trigger is the issue number the repo-check ran on (re-armed each run); it gets
// a one-line pointer to the report so the trigger accumulates a run history.
// footer, when non-empty, is the agent/account provenance line appended to the
// report body (parity with postResult).
func (r *Runner) fileRepoCheckReport(ctx context.Context, trigger int, report, footer, runID string) error {
	st := r.store(trigger)

	created, err := r.recordedRepoCheckReport(st, runID)
	if err != nil {
		return err
	}

	if created == 0 {
		created, err = r.createRepoCheckReport(ctx, st, report, footer, runID)
		if err != nil {
			return err
		}
		slog.InfoContext(ctx, "repo-check: filed readiness report",
			"component", "loop", "loop", r.Repo.Name, "issue", created, "trigger", trigger)
	}

	return r.ensureRepoCheckLinks(ctx, st, trigger, created, runID)
}

// recordedRepoCheckReport returns the report issue number already filed for
// runID, or 0 if none. It checks the durable meta record first and falls back
// to the in-body run marker on the forge — the latter covers a meta dir wiped
// after the report was created but before finishOne finished.
func (r *Runner) recordedRepoCheckReport(st *meta.Store, runID string) (int, error) {
	if v, ok, err := st.Get(repoCheckReportKey); err != nil {
		return 0, err
	} else if ok {
		gotRun, gotNum := parseRepoCheckRecord(v)
		if gotRun == runID {
			return gotNum, nil
		}
	}

	existing, err := r.Tracker.ListIssuesByLabel(context.Background(), RepoCheckReportLabel, false /* all states */)
	if err != nil {
		return 0, fmt.Errorf("list repo-check reports: %w", err)
	}
	marker := repoCheckRunMarker(runID)
	for _, iss := range existing {
		if strings.Contains(iss.Body, marker) {
			// The report exists on the forge but our meta lost the record
			// (e.g. wiped volume). Adopt it so we neither duplicate it nor
			// re-run the create path.
			if err := st.Set(repoCheckReportKey, formatRepoCheckRecord(runID, iss.Number)); err != nil {
				return 0, err
			}
			return iss.Number, nil
		}
	}
	return 0, nil
}

// createRepoCheckReport files the new report issue and durably records it before
// returning, so a crash after creation cannot cause a duplicate on retry.
func (r *Runner) createRepoCheckReport(ctx context.Context, st *meta.Store, report, footer, runID string) (int, error) {
	prev, err := r.previousReportNumber(ctx, 0)
	if err != nil {
		return 0, err
	}
	if err := r.Tracker.EnsureLabel(ctx, RepoCheckReportLabel, repoCheckReportLabelDesc); err != nil {
		return 0, fmt.Errorf("ensure %s label: %w", RepoCheckReportLabel, err)
	}
	created, err := r.Tracker.CreateIssue(ctx,
		repoCheckTitle(runID),
		repoCheckReportBody(repoCheckRunMarker(runID), report, footer, prev),
		[]string{RepoCheckReportLabel, repoCheckQueueLabel})
	if err != nil {
		return 0, fmt.Errorf("create repo-check report issue: %w", err)
	}
	if err := st.Set(repoCheckReportKey, formatRepoCheckRecord(runID, created.Number)); err != nil {
		return 0, err
	}
	return created.Number, nil
}

// ensureRepoCheckLinks posts the two chain comments — a forward-link on the
// predecessor report and a pointer on the trigger issue — exactly once per run.
// Both comments are best effort: the report's own back-link already records the
// chain, so a failed comment must not fail the run. Attempting is recorded
// durably (repoCheckLinkedKey) so a retry after the report is filed neither
// re-posts nor is silently skipped.
func (r *Runner) ensureRepoCheckLinks(ctx context.Context, st *meta.Store, trigger, created int, runID string) error {
	if v, ok, err := st.Get(repoCheckLinkedKey); err != nil {
		return err
	} else if ok && v == runID {
		return nil
	}

	prev, err := r.previousReportNumber(ctx, created)
	if err != nil {
		return err
	}
	if prev > 0 {
		note := fmt.Sprintf("➡️ Superseded by the next readiness check: #%d", created)
		if err := r.Tracker.CreateComment(ctx, prev, note); err != nil {
			slog.WarnContext(ctx, "repo-check: could not forward-link previous report",
				"component", "loop", "loop", r.Repo.Name, "prev", prev, "new", created, "err", err.Error())
		}
	}
	pointer := fmt.Sprintf("agentloop filed the readiness report as #%d.", created)
	if err := r.Tracker.CreateComment(ctx, trigger, pointer); err != nil {
		slog.WarnContext(ctx, "repo-check: could not point trigger issue at report",
			"component", "loop", "loop", r.Repo.Name, "trigger", trigger, "new", created, "err", err.Error())
	}
	return st.Set(repoCheckLinkedKey, runID)
}

// previousReportNumber returns the highest report issue number strictly below
// exclude (the predecessor of a just-created report), or the highest of all
// reports when exclude is 0 (the predecessor of the report about to be created).
func (r *Runner) previousReportNumber(ctx context.Context, exclude int) (int, error) {
	reports, err := r.Tracker.ListIssuesByLabel(ctx, RepoCheckReportLabel, false)
	if err != nil {
		return 0, fmt.Errorf("list repo-check reports: %w", err)
	}
	highest := 0
	for _, iss := range reports {
		if exclude > 0 && iss.Number >= exclude {
			continue
		}
		if iss.Number > highest {
			highest = iss.Number
		}
	}
	return highest, nil
}

// repoCheckAcpxConfig loads the run's acpx config so runFooter can name the
// agent/account that produced the report, falling back to the runner's base
// config when the per-run file is absent (mirrors postResult).
func repoCheckAcpxConfig(runDir string, base *agent.Config) *agent.Config {
	if cfg, err := agent.LoadConfig(filepath.Join(runDir, agent.AcpxConfigFile)); err == nil {
		return cfg
	}
	return base
}

// repoCheckRunMarker is the hidden, per-run marker embedded in every report
// issue body. runID is the run directory basename (run-<ts>), unique per run. It
// is a secondary idempotency guard behind the durable meta record, used to
// re-adopt a report whose meta record was lost.
func repoCheckRunMarker(runID string) string {
	return fmt.Sprintf("<!-- repo-check-run: %s -->", runID)
}

// formatRepoCheckRecord / parseRepoCheckRecord (de)serialise the durable
// "<runID>\n<issueNumber>" meta value.
func formatRepoCheckRecord(runID string, number int) string {
	return runID + "\n" + strconv.Itoa(number)
}

func parseRepoCheckRecord(v string) (runID string, number int) {
	runID, num, ok := strings.Cut(strings.TrimSpace(v), "\n")
	if !ok {
		return "", 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(num))
	if err != nil {
		return "", 0
	}
	return runID, n
}

// repoCheckReportBody assembles the report issue body: the run marker, the
// agent's report verbatim, an optional provenance footer, and a back-link to
// the previous report when one exists.
func repoCheckReportBody(marker, report, footer string, prev int) string {
	var b strings.Builder
	b.WriteString(marker)
	b.WriteString("\n\n")
	b.WriteString(strings.TrimSpace(report))
	if prev > 0 {
		fmt.Fprintf(&b, "\n\n---\n_Previous readiness check: #%d_", prev)
	}
	if footer != "" {
		b.WriteString("\n\n")
		b.WriteString(footer)
	}
	b.WriteString("\n")
	return b.String()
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

// latestReportNumber returns the highest issue number among the given report
// issues, or 0 when there is none. Kept for tests that assert on report
// ordering; production paths go through previousReportNumber.
func latestReportNumber(issues []forges.Issue) int {
	highest := 0
	for _, iss := range issues {
		if iss.Number > highest {
			highest = iss.Number
		}
	}
	return highest
}
