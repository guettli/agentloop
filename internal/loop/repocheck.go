package loop

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/meta"
)

// reportSpec captures everything that differs between the built-in prompts
// whose deliverable is a fresh, chained tracking issue rather than a comment on
// the triggering issue (the reportIssue: true prompts — repo-check and retro).
// The filing machinery (fileReport and friends) is identical for all of them;
// only the marker label, title, meta keys and human-facing wording change, so
// each such prompt supplies one reportSpec and shares the code.
//
// Keeping the specs separate also keeps each prompt's report *chain* separate:
// previousReportNumber lists by markerLabel, so a repo-check report never links
// to a retro report or vice versa even when both prompts run on the same loop.
type reportSpec struct {
	// promptName is the built-in prompt this spec serves (Prompt.Name).
	promptName string
	// markerLabel is the plain (non-loop/*) label every report of this kind
	// carries so the whole chain is discoverable via ListIssuesByLabel. It
	// lives OUTSIDE the loop/ namespace on purpose: the report issue then
	// travels through the queue prompt's loop/* state machine, and a loop/*
	// marker would both violate the single-loop-label-per-issue invariant and
	// be stripped by withLoopLabel on the first transition.
	markerLabel string
	markerDesc  string
	// queueLabel is the loop/* input label added to every report so a
	// downstream prompt (the planner) picks up whatever the report found and
	// turns it into work.
	queueLabel string
	// titlePrefix opens every report's title; a timestamp derived from the run
	// id is appended so successive reports are distinguishable and sortable.
	titlePrefix string
	// reportKey and linkedKey are the per-trigger meta keys that make report
	// filing durable and idempotent. They are FIXED names (not suffixed by run
	// id) so cleanup can delete them without knowing the run, and their value
	// carries the run id so a re-armed trigger running a fresh check does not
	// mistake a previous run's report for its own.
	reportKey string
	linkedKey string
	// runMarkerFmt is the hidden, per-run body marker (a Printf format taking
	// the run id) embedded in every report issue. It is a secondary idempotency
	// guard behind the durable meta record, used to re-adopt a report whose
	// meta record was lost.
	runMarkerFmt string
	// backlinkFmt, supersededFmt and pointerFmt are the human-facing chain
	// strings: the back-link appended to a new report, the forward-link comment
	// on its predecessor, and the pointer comment on the trigger. Each is a
	// Printf format taking one issue number.
	backlinkFmt   string
	supersededFmt string
	pointerFmt    string
	// logNoun labels this report kind in slog lines and failure messages.
	logNoun string
}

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
// make report filing durable and idempotent. See reportSpec.reportKey and
// AGENTS.md ("state must survive a fresh worker Pod"):
//
//   - repoCheckReportKey holds "<runID>\n<reportIssueNumber>" once the report
//     for that run has been created.
//   - repoCheckLinkedKey holds "<runID>" once that report's back/forward links
//     have been posted.
//
// Keyed durably in the trigger's meta dir rather than in the report body,
// because the report carries loop/plan and the planner (updateIssueBody) later
// rewrites that body and drops any in-body marker — so the body cannot be the
// source of truth for "already filed". The in-body run marker is kept only as a
// secondary guard for the narrow case where the meta dir was wiped mid-flight.
const repoCheckReportKey = "repocheck-report"
const repoCheckLinkedKey = "repocheck-linked"

// repoCheckReportSpec is the reportSpec for the built-in repo-check prompt.
var repoCheckReportSpec = reportSpec{
	promptName:    "repo-check",
	markerLabel:   RepoCheckReportLabel,
	markerDesc:    repoCheckReportLabelDesc,
	queueLabel:    repoCheckQueueLabel,
	titlePrefix:   repoCheckTitlePrefix,
	reportKey:     repoCheckReportKey,
	linkedKey:     repoCheckLinkedKey,
	runMarkerFmt:  "<!-- repo-check-run: %s -->",
	backlinkFmt:   "_Previous readiness check: #%d_",
	supersededFmt: "➡️ Superseded by the next readiness check: #%d",
	pointerFmt:    "agentloop filed the readiness report as #%d.",
	logNoun:       "repo-check",
}

// reportSpecFor selects the reportSpec for a reportIssue: true prompt. The retro
// prompt gets its own spec (separate marker label, title and report chain);
// every other reportIssue prompt — including a user-authored one — keeps the
// repo-check behaviour that has always been the reportIssue default.
func reportSpecFor(p *config.Prompt) reportSpec {
	if p.Name == retroReportSpec.promptName {
		return retroReportSpec
	}
	return repoCheckReportSpec
}

// fileReport publishes a report run's final message (report) as a fresh tracking
// issue and chains it to the previous report of the same kind. It is the
// reportIssue-prompt counterpart of postResult: instead of commenting on or
// updating the triggering issue, the report becomes its own issue.
//
// The whole operation is idempotent, keyed durably on runID: a report already
// recorded for this run (in the trigger's meta) means a previous finishOne for
// this same run already filed it (e.g. a later finishOne step failed and the
// tick retried), so it is not re-created. New report -> new issue labelled the
// spec's marker label + queue label, linked back to its predecessor, with a
// forward-link comment on the predecessor and a pointer comment on the trigger.
//
// trigger is the issue number the prompt ran on (re-armed each run); it gets a
// one-line pointer to the report so the trigger accumulates a run history.
// footer, when non-empty, is the agent/account provenance line appended to the
// report body (parity with postResult).
func (r *Runner) fileReport(ctx context.Context, spec reportSpec, trigger int, report, footer, runID string) error {
	st := r.store(trigger)

	created, err := r.recordedReport(st, spec, runID)
	if err != nil {
		return err
	}

	if created == 0 {
		created, err = r.createReport(ctx, spec, st, report, footer, runID)
		if err != nil {
			return err
		}
		slog.InfoContext(ctx, spec.logNoun+": filed report",
			"component", "loop", "loop", r.Repo.Name, "issue", created, "trigger", trigger)
	}

	return r.ensureReportLinks(ctx, spec, st, trigger, created, runID)
}

// recordedReport returns the report issue number already filed for runID, or 0
// if none. It checks the durable meta record first and falls back to the in-body
// run marker on the forge — the latter covers a meta dir wiped after the report
// was created but before finishOne finished.
func (r *Runner) recordedReport(st *meta.Store, spec reportSpec, runID string) (int, error) {
	if v, ok, err := st.Get(spec.reportKey); err != nil {
		return 0, err
	} else if ok {
		gotRun, gotNum := parseReportRecord(v)
		if gotRun == runID {
			return gotNum, nil
		}
	}

	existing, err := r.Tracker.ListIssuesByLabel(context.Background(), spec.markerLabel, false /* all states */)
	if err != nil {
		return 0, fmt.Errorf("list %s reports: %w", spec.logNoun, err)
	}
	marker := reportRunMarker(spec, runID)
	for _, iss := range existing {
		if strings.Contains(iss.Body, marker) {
			// The report exists on the forge but our meta lost the record
			// (e.g. wiped volume). Adopt it so we neither duplicate it nor
			// re-run the create path.
			if err := st.Set(spec.reportKey, formatReportRecord(runID, iss.Number)); err != nil {
				return 0, err
			}
			return iss.Number, nil
		}
	}
	return 0, nil
}

// createReport files the new report issue and durably records it before
// returning, so a crash after creation cannot cause a duplicate on retry.
func (r *Runner) createReport(ctx context.Context, spec reportSpec, st *meta.Store, report, footer, runID string) (int, error) {
	prev, err := r.previousReportNumber(ctx, spec, 0)
	if err != nil {
		return 0, err
	}
	if err := r.Tracker.EnsureLabel(ctx, spec.markerLabel, spec.markerDesc); err != nil {
		return 0, fmt.Errorf("ensure %s label: %w", spec.markerLabel, err)
	}
	created, err := r.Tracker.CreateIssue(ctx,
		reportTitle(spec, runID),
		reportBody(spec, reportRunMarker(spec, runID), report, footer, prev),
		[]string{spec.markerLabel, spec.queueLabel})
	if err != nil {
		return 0, fmt.Errorf("create %s report issue: %w", spec.logNoun, err)
	}
	if err := st.Set(spec.reportKey, formatReportRecord(runID, created.Number)); err != nil {
		return 0, err
	}
	return created.Number, nil
}

// ensureReportLinks posts the two chain comments — a forward-link on the
// predecessor report and a pointer on the trigger issue — exactly once per run.
// Both comments are best effort: the report's own back-link already records the
// chain, so a failed comment must not fail the run. Attempting is recorded
// durably (spec.linkedKey) so a retry after the report is filed neither
// re-posts nor is silently skipped.
func (r *Runner) ensureReportLinks(ctx context.Context, spec reportSpec, st *meta.Store, trigger, created int, runID string) error {
	if v, ok, err := st.Get(spec.linkedKey); err != nil {
		return err
	} else if ok && v == runID {
		return nil
	}

	prev, err := r.previousReportNumber(ctx, spec, created)
	if err != nil {
		return err
	}
	if prev > 0 {
		note := fmt.Sprintf(spec.supersededFmt, created)
		if err := r.Tracker.CreateComment(ctx, prev, note); err != nil {
			slog.WarnContext(ctx, spec.logNoun+": could not forward-link previous report",
				"component", "loop", "loop", r.Repo.Name, "prev", prev, "new", created, "err", err.Error())
		}
	}
	pointer := fmt.Sprintf(spec.pointerFmt, created)
	if err := r.Tracker.CreateComment(ctx, trigger, pointer); err != nil {
		slog.WarnContext(ctx, spec.logNoun+": could not point trigger issue at report",
			"component", "loop", "loop", r.Repo.Name, "trigger", trigger, "new", created, "err", err.Error())
	}
	return st.Set(spec.linkedKey, runID)
}

// previousReportNumber returns the highest report issue number strictly below
// exclude (the predecessor of a just-created report), or the highest of all
// reports when exclude is 0 (the predecessor of the report about to be created).
// It lists only reports carrying spec.markerLabel, so each prompt's report chain
// is independent.
func (r *Runner) previousReportNumber(ctx context.Context, spec reportSpec, exclude int) (int, error) {
	reports, err := r.Tracker.ListIssuesByLabel(ctx, spec.markerLabel, false)
	if err != nil {
		return 0, fmt.Errorf("list %s reports: %w", spec.logNoun, err)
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

// reportAcpxConfig loads the run's acpx config so runFooter can name the
// agent/account that produced the report, falling back to the runner's base
// config when the per-run file is absent (mirrors postResult).
func reportAcpxConfig(runDir string, base *agent.Config) *agent.Config {
	if cfg, err := agent.LoadConfig(filepath.Join(runDir, agent.AcpxConfigFile)); err == nil {
		return cfg
	}
	return base
}

// reportRunMarker is the hidden, per-run marker embedded in every report issue
// body. runID is the run directory basename (run-<ts>), unique per run. It is a
// secondary idempotency guard behind the durable meta record, used to re-adopt a
// report whose meta record was lost.
func reportRunMarker(spec reportSpec, runID string) string {
	return fmt.Sprintf(spec.runMarkerFmt, runID)
}

// formatReportRecord / parseReportRecord (de)serialise the durable
// "<runID>\n<issueNumber>" meta value.
func formatReportRecord(runID string, number int) string {
	return runID + "\n" + strconv.Itoa(number)
}

func parseReportRecord(v string) (runID string, number int) {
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

// reportBody assembles the report issue body: the run marker, the agent's report
// verbatim, an optional provenance footer, and a back-link to the previous
// report when one exists.
func reportBody(spec reportSpec, marker, report, footer string, prev int) string {
	var b strings.Builder
	b.WriteString(marker)
	b.WriteString("\n\n")
	b.WriteString(strings.TrimSpace(report))
	if prev > 0 {
		b.WriteString("\n\n---\n")
		fmt.Fprintf(&b, spec.backlinkFmt, prev)
	}
	if footer != "" {
		b.WriteString("\n\n")
		b.WriteString(footer)
	}
	b.WriteString("\n")
	return b.String()
}

// reportTitle derives a human-readable, sortable title from the run id
// (run-<ts>). It is deterministic — no wall clock — so a re-filed run keeps the
// same title. On an unparseable id it falls back to the raw stamp rather than
// failing.
func reportTitle(spec reportSpec, runID string) string {
	stamp := strings.TrimSuffix(strings.TrimPrefix(runID, "run-"), "Z")
	if t, err := time.Parse("20060102T150405.000000000", stamp); err == nil {
		return fmt.Sprintf("%s — %s UTC", spec.titlePrefix, t.Format("2006-01-02 15:04:05"))
	}
	return fmt.Sprintf("%s — %s", spec.titlePrefix, strings.TrimPrefix(runID, "run-"))
}
