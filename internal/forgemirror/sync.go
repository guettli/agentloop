package forgemirror

import (
	"context"
	"errors"
	"fmt"
)

// ListFetcher is the list-level forge surface ColdSync / ResyncLists depend on.
// Like Fetcher it is implemented by a tracker-backed adapter so forgemirror
// stays decoupled from internal/tracker.
type ListFetcher interface {
	// FetchIssuesByLabel lists issues carrying label (open + closed) as rows.
	FetchIssuesByLabel(ctx context.Context, label string) ([]IssueRow, error)
	// FetchPRsByLabel lists open PRs carrying label as rows.
	FetchPRsByLabel(ctx context.Context, label string) ([]PRRow, error)
	// FetchOpenPRs lists every open PR as rows.
	FetchOpenPRs(ctx context.Context) ([]PRRow, error)
}

// ResyncStats summarises one ResyncLists run.
type ResyncStats struct {
	IssuesSeen int
	PRsSeen    int
}

// ResyncLists re-lists the labels the loop cares about and upserts every issue
// and PR row, so a list-by-label query returns the same set the forge has. It
// is the shared core run from two triggers: ColdSync at startup and the hourly
// backstop. Because reads never GET, this (plus webhook-driven reconciles) is
// the only way the mirror learns about newly-labelled work.
//
// It is list-driven on purpose: re-listing discovers issues that entered a
// watched label set while a webhook was dropped, which a per-row staleness
// sweep could not (there is no row to scan for an unseen issue). Upserts are
// idempotent and honour the updated_at guard, so re-listing an unchanged repo
// writes nothing and cannot regress a row.
//
// A failure on one label is collected and the rest still run; the joined error
// is returned so the caller can log it without aborting the whole sync.
func (m *Mirror) ResyncLists(ctx context.Context, lf ListFetcher, issueLabels, prLabels []string) (ResyncStats, error) {
	var (
		stats ResyncStats
		errs  []error
	)

	for _, label := range dedupe(issueLabels) {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		issues, err := lf.FetchIssuesByLabel(ctx, label)
		if err != nil {
			errs = append(errs, fmt.Errorf("resync issues for label %q: %w", label, err))
			continue
		}
		for _, row := range issues {
			if _, err := m.UpsertIssue(row); err != nil {
				errs = append(errs, err)
				continue
			}
			stats.IssuesSeen++
		}
	}

	for _, label := range dedupe(prLabels) {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		prs, err := lf.FetchPRsByLabel(ctx, label)
		if err != nil {
			errs = append(errs, fmt.Errorf("resync prs for label %q: %w", label, err))
			continue
		}
		stats.PRsSeen += m.upsertPRs(prs, &errs)
	}

	if err := ctx.Err(); err != nil {
		return stats, err
	}
	openPRs, err := lf.FetchOpenPRs(ctx)
	if err != nil {
		errs = append(errs, fmt.Errorf("resync open prs: %w", err))
	} else {
		stats.PRsSeen += m.upsertPRs(openPRs, &errs)
	}

	return stats, errors.Join(errs...)
}

// ColdSync is the startup trigger for ResyncLists. It runs serially before the
// loop's first tick. Callers treat a returned error as non-fatal (log and start
// anyway: the mirror just fills in on the first reconcile / next hourly resync).
func (m *Mirror) ColdSync(ctx context.Context, lf ListFetcher, issueLabels, prLabels []string) (ResyncStats, error) {
	return m.ResyncLists(ctx, lf, issueLabels, prLabels)
}

func (m *Mirror) upsertPRs(prs []PRRow, errs *[]error) int {
	n := 0
	for _, row := range prs {
		if _, err := m.UpsertPR(row); err != nil {
			*errs = append(*errs, err)
			continue
		}
		n++
	}
	return n
}

func dedupe(ss []string) []string {
	seen := make(map[string]bool, len(ss))
	var out []string
	for _, s := range ss {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
