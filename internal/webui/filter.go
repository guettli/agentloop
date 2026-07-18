package webui

import (
	"strconv"
	"strings"
	"time"
)

// WaitState is the coarse "what is the issue waiting on right now" bucket the
// loop view filters and chips render off. It mirrors the live-state subset of
// the per-issue timeline reasons (internal/loop.WaitReason) so the loop view
// and the timeline strip speak the same vocabulary — see ClassifyWait.
type WaitState string

const (
	// WaitStateRunning: a live agent owns the issue's lock.
	WaitStateRunning WaitState = "running"
	// WaitStateStale: the lock file is present but the owner process is gone.
	WaitStateStale WaitState = "stale"
	// WaitStateCI: the latest run succeeded under a prompt with a CI gate and
	// the per-issue session key is still present (the loop runner only clears
	// it on terminal cleanup), i.e. the issue is parked waiting for the PR's
	// CI to land.
	WaitStateCI WaitState = "ci"
	// WaitStateHuman: the latest run is a terminal success that has cleared
	// its session — the next move is a human one (review, merge, close, or
	// flipping a label to advance the loop).
	WaitStateHuman WaitState = "human"
	// WaitStateAgent: no run yet, or the latest run failed and agentloop is
	// expected to retry/dispatch the next run.
	WaitStateAgent WaitState = "agent"
	// WaitStateFailed: the latest run ended in failure (error/crash) and the
	// outcome is still the most recent signal on the issue.
	WaitStateFailed WaitState = "failed"
	// WaitStateClosed: the forge reports the issue as closed. Terminal — no
	// one is waiting on a closed issue, so the live wait vocabulary would be
	// misleading (issue #763). Mirrors the "closed" chip rendered on the
	// issue body by internal/loop.renderWaitStateNote.
	WaitStateClosed WaitState = "closed"
)

// allWaitStates is the canonical set the API handler validates against. Kept
// in sync with the constants above; ordering doesn't matter, only membership.
var allWaitStates = map[WaitState]bool{
	WaitStateRunning: true,
	WaitStateStale:   true,
	WaitStateCI:      true,
	WaitStateHuman:   true,
	WaitStateAgent:   true,
	WaitStateFailed:  true,
	WaitStateClosed:  true,
}

// ParseWaitState returns the WaitState for the given query-param value, or
// ok=false when the string is not a recognised bucket. Used by the API handler
// to reject bad ?wait= values with 400 instead of silently dropping them.
func ParseWaitState(s string) (WaitState, bool) {
	w := WaitState(s)
	return w, allWaitStates[w]
}

// ClassifyWait buckets one IssueView into a single WaitState. ciGateLabel is
// the prompt's CIGateLabel (empty if the prompt does not gate on CI) — needed
// to tell a "done" run apart from a "parked waiting on PR CI" one, same rule
// the dashboard summary classifier already uses. agentLabels is the union of
// every prompt's InputLabel and InProcessLabel; when the issue currently
// carries any of them the loop owes the next move and the row must not read
// as "waiting for human" even if the last run succeeded (issue #910 — a
// re-triggered stage, feedback-driven resume, or the race window between
// setting InProcessLabel and writing the lock file leaves a stale successful
// Result on disk beside a live agent-owned label).
//
// A closed issue always classifies as WaitStateClosed regardless of the live
// signals (lock, session, run outcome) — the live wait vocabulary reads as
// "someone is waiting" and would be misleading once the ticket is done (issue
// #763). This mirrors renderWaitStateNote in internal/loop/waitstate.go, which
// pins the same terminal chip on the issue body.
//
// The rest of the precedence mirrors classify() in data.go: a live lock
// dominates everything, then a stale lock, then agent-owned labels, then run
// outcomes. The frontend's badge helper (frontend/src/lib/issueStatus.ts)
// renders off the same buckets so the chip on a row and the filter chip
// selecting that row are always consistent.
func ClassifyWait(iv IssueView, ciGateLabel string, agentLabels map[string]bool) WaitState {
	if iv.Closed {
		return WaitStateClosed
	}
	if iv.HasLock && iv.LockLive {
		return WaitStateRunning
	}
	if iv.HasLock && !iv.LockLive {
		return WaitStateStale
	}
	// Agent-owned label (InputLabel or InProcessLabel) on the issue means the
	// loop owes the next move — override any stale successful Result that
	// would otherwise pull the row into WaitStateHuman. When the forge mirror
	// is not wired iv.Labels is nil and this loop is a no-op, preserving the
	// pre-#910 behaviour.
	for _, l := range iv.Labels {
		if agentLabels[l] {
			return WaitStateAgent
		}
	}
	if iv.Result == nil {
		return WaitStateAgent
	}
	if !iv.Result.Success {
		return WaitStateFailed
	}
	// Successful run: CI-gated + live session means we're parked on PR CI;
	// a cleared session means the agent's part is done and the next move is
	// a human one.
	if ciGateLabel != "" && iv.HasSession {
		return WaitStateCI
	}
	return WaitStateHuman
}

// IssueFilter is the optional filter applied by IssuesWindow before pagination
// (issue #541). Empty / nil fields are not enforced, so the zero value matches
// every open issue. Closed issues are always excluded unless Waits contains
// WaitStateClosed (issue #895).
type IssueFilter struct {
	// Query is a case-insensitive substring match against the issue number,
	// title and prompt. Empty disables.
	Query string

	// Waits restricts the result to issues whose ClassifyWait bucket is in the
	// set. Empty disables (all wait states pass).
	Waits []WaitState

	// Labels requires every named label to be present on the issue (AND-match).
	// Empty disables. Labels rely on the forge mirror being wired; without a
	// mirror IssueView.Labels is nil and the filter never matches.
	Labels []string

	// HasPR, when non-nil, restricts to issues that do (true) or do not (false)
	// have at least one of PlanPRNumber / CodePRNumber set.
	HasPR *bool

	// AgeMax, when non-zero, requires the issue's latest run to be no older
	// than this. Issues with no recorded run are excluded.
	// AgeMin, when non-zero, requires the issue's latest run to be at least
	// this old. Issues with no recorded run are excluded.
	AgeMin time.Duration
	AgeMax time.Duration
}

// matches reports whether iv passes every set predicate. ciGateLabel is the
// prompt's CIGateLabel for iv and agentLabels is the loop's InputLabel ∪
// InProcessLabel set — both needed to wait-classify in the same way the
// loop-view chip does.
//
// Closed issues are excluded unless the caller opts them in by including
// WaitStateClosed in Waits (issue #895) — the loop view is the "who is
// waiting" list and a closed issue by definition has no waiter, so leaving
// them in silently pollutes the top of the list.
func (f IssueFilter) matches(iv IssueView, ciGateLabel string, agentLabels map[string]bool, now time.Time) bool {
	want := ClassifyWait(iv, ciGateLabel, agentLabels)
	if want == WaitStateClosed && !containsWait(f.Waits, WaitStateClosed) {
		return false
	}
	if f.Query != "" && !matchesQuery(iv, f.Query) {
		return false
	}
	if len(f.Waits) > 0 && !containsWait(f.Waits, want) {
		return false
	}
	if len(f.Labels) > 0 {
		// AND-match: every requested label must be on the issue. Linear scan
		// over Labels keeps the allocation count flat — issue label sets are
		// short in practice.
		for _, want := range f.Labels {
			found := false
			for _, have := range iv.Labels {
				if have == want {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
	}
	if f.HasPR != nil {
		hasPR := iv.PlanPRNumber > 0 || iv.CodePRNumber > 0
		if hasPR != *f.HasPR {
			return false
		}
	}
	if f.AgeMin > 0 || f.AgeMax > 0 {
		if !iv.HasLatestRun {
			return false
		}
		age := now.Sub(iv.LatestRunStart)
		if f.AgeMin > 0 && age < f.AgeMin {
			return false
		}
		if f.AgeMax > 0 && age > f.AgeMax {
			return false
		}
	}
	return true
}

// containsWait reports whether want is one of the WaitStates in ws. Kept as a
// tiny helper so the matches predicate reads as a chain of one-liners.
func containsWait(ws []WaitState, want WaitState) bool {
	for _, w := range ws {
		if w == want {
			return true
		}
	}
	return false
}

// matchesQuery reports whether the query substring (case-insensitive) appears
// in any of: the issue number printed as decimal, the title, or the prompt.
// The body is intentionally excluded — bodies can be many KB and would let a
// short query match almost every issue.
func matchesQuery(iv IssueView, q string) bool {
	needle := strings.ToLower(q)
	if strings.Contains(strings.ToLower(iv.Title), needle) {
		return true
	}
	if strings.Contains(strings.ToLower(iv.Prompt), needle) {
		return true
	}
	if strings.Contains(strconv.Itoa(iv.Number), needle) {
		return true
	}
	return false
}
