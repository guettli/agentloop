package loop

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"

	forges "github.com/git-pkgs/forge"
)

// supervisorNotifiedKey is the per-issue meta key set once a notification has
// been delivered for the issue's current sojourn in SupervisorLabel. It lets
// notifySupervisor dedupe across ticks so a long-standing escalated issue is
// announced exactly once. The key is cleared as soon as the issue stops being
// an OPEN issue carrying SupervisorLabel -- the label is removed, or the issue
// is closed -- so a future escalation notifies again. Reopening a closed,
// still-labelled issue therefore re-announces it, which is the right call: it
// is an outstanding escalation again.
const supervisorNotifiedKey = "supervisor-notified"

// notifySupervisor runs once per tick after every prompt has been processed.
// It walks OPEN issues carrying SupervisorLabel and sends a notification for
// each one we have not yet announced (regardless of whether agentloop applied
// the label itself or a human did so manually). Issues that have left that set
// since the last tick -- label removed or issue closed -- get their dedupe
// state cleared so the next escalation triggers a fresh notification.
//
// Notification failures are logged but never returned: an unreachable SMTP
// server must not derail the tick. The dedupe key is only written after a
// successful send, so transient failures get retried automatically next tick.
func (r *Runner) notifySupervisor(ctx context.Context) error {
	if r.Notifier == nil {
		return nil
	}
	// openOnly: a CLOSED issue is not an outstanding escalation. Passing false
	// here counted every issue that had ever carried the label, so the gauge
	// below could never fall back to zero -- measured 2026-10-05 at 72 on a repo
	// with ZERO open escalations, against 74 closed ones (#1474). It also meant a
	// closed-but-labelled issue could still raise a notification.
	issues, err := r.Tracker.ListIssuesByLabel(ctx, SupervisorLabel, true)
	if err != nil {
		return fmt.Errorf("list %q: %w", SupervisorLabel, err)
	}
	// Record the current level for the agentloop_issues_need_supervisor gauge so
	// Alertmanager can page on outstanding escalations without shoutrrr (see
	// docs/alerting). The scheduler always wires a notifier — a no-op one when no
	// URLs are configured — so this runs for Alertmanager-only setups too.
	//
	// The level is OPEN escalations, which is what "outstanding" means: a gauge
	// that counts closed ones never returns to zero, so an alert on it fires for
	// ever and the number in the tick log reads as a backlog that is not there.
	r.stats.needSupervisor = len(issues)
	r.stats.needSupervisorKnown = true
	seen := map[int]bool{}
	var errs []error
	for _, issue := range issues {
		seen[issue.Number] = true
		if err := r.notifySupervisorOne(ctx, issue); err != nil {
			errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
		}
	}
	if err := r.clearStaleSupervisorMarks(seen); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// notifySupervisorOne sends one notification per issue still carrying
// SupervisorLabel. The dedupe key is written only after a successful send so
// a transient notification failure is retried on the next tick.
func (r *Runner) notifySupervisorOne(ctx context.Context, issue forges.Issue) error {
	st := r.store(issue.Number)
	_, already, err := st.Get(supervisorNotifiedKey)
	if err != nil {
		return err
	}
	if already {
		return nil
	}
	title := fmt.Sprintf("[%s] Issue #%d needs supervisor", r.Repo.Name, issue.Number)
	body := fmt.Sprintf("Issue #%d: %s\n%s\n\nLabel %s set; agentloop will not act on it until cleared.",
		issue.Number, issue.Title, issue.HTMLURL, SupervisorLabel)
	if err := r.Notifier.Notify(ctx, title, body); err != nil {
		slog.ErrorContext(ctx, "supervisor notification failed",
			"component", "supervisor-notify", "issue", issue.Number, "err", err)
		return nil
	}
	r.stats.supervisorNotified++
	return st.Set(supervisorNotifiedKey, r.now().UTC().Format("20060102T150405Z"))
}

// clearStaleSupervisorMarks drops the dedupe key from every meta directory
// whose issue is no longer an open issue carrying SupervisorLabel. Without
// this a human moving an issue back to an InputLabel and then back to
// SupervisorLabel later would silently skip the second notification.
//
// stillFlagged comes from the open-only listing, so closing a labelled issue
// also clears the mark. That is deliberate: a closed escalation is finished,
// and if it is reopened it is outstanding again and worth announcing.
func (r *Runner) clearStaleSupervisorMarks(stillFlagged map[int]bool) error {
	numbers, err := listMetaIssueNumbers(r.IssuesDir)
	if err != nil {
		return err
	}
	var errs []error
	for _, n := range numbers {
		if stillFlagged[n] {
			continue
		}
		if _, ok, err := r.store(n).Get(supervisorNotifiedKey); err != nil {
			errs = append(errs, fmt.Errorf("issue %d: read %s: %w", n, supervisorNotifiedKey, err))
			continue
		} else if !ok {
			continue
		}
		if err := r.store(n).Delete(supervisorNotifiedKey); err != nil {
			errs = append(errs, fmt.Errorf("issue %d: clear %s: %w", n, supervisorNotifiedKey, err))
		}
	}
	return errors.Join(errs...)
}

// listMetaIssueNumbers returns the issue numbers of every NNNN.meta directory
// under issuesDir. A missing directory is not an error (the loop simply has
// no per-issue state yet).
func listMetaIssueNumbers(issuesDir string) ([]int, error) {
	entries, err := os.ReadDir(issuesDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		n, ok := metaDirNumber(e.Name())
		if !ok {
			continue
		}
		out = append(out, n)
	}
	return out, nil
}
