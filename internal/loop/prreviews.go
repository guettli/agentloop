package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/tracker"
)

// prReviewSeenKey is the per-issue meta key holding the IDs of every PR review
// and inline review comment the loop has already dealt with — forwarded to
// the agent, deliberately skipped, or baselined (issue #1432). Like
// prFeedbackLastIDKey it is not reset by cleanup.
//
// It is a set, not a max-ID watermark. GitHub hands a review and its inline
// comments their IDs when the reviewer starts drafting, and only publishes
// them on submit, so a long review can surface with IDs below ones the loop
// has already forwarded. A watermark would drop it — the very silent loss
// this feedback path exists to fix.
const prReviewSeenKey = "pr-review-seen"

// prReviewSeen is the JSON shape of prReviewSeenKey. Reviews and inline
// comments are separate ID sequences, so they are kept apart.
type prReviewSeen struct {
	Reviews  []int64 `json:"reviews"`
	Comments []int64 `json:"comments"`
}

func (s *prReviewSeen) has(it tracker.ReviewFeedback) bool {
	if it.Kind == tracker.ReviewKindComment {
		return slices.Contains(s.Comments, it.ID)
	}
	return slices.Contains(s.Reviews, it.ID)
}

func (s *prReviewSeen) add(it tracker.ReviewFeedback) {
	if s.has(it) {
		return
	}
	if it.Kind == tracker.ReviewKindComment {
		s.Comments = append(s.Comments, it.ID)
	} else {
		s.Reviews = append(s.Reviews, it.ID)
	}
}

// prReviewFeedback is the review feedback a poll found, plus the seen set to
// persist once it has been forwarded.
type prReviewFeedback struct {
	fresh []tracker.ReviewFeedback
	// seen is the stored set extended with everything this poll settled.
	// nil when the tracker cannot list reviews.
	seen *prReviewSeen
}

// pollPRReviews lists PR prNumber's reviews and inline review comments and
// returns the ones that still need forwarding. A tracker that cannot list
// reviews reports none.
//
// The first time an issue is polled with no seen set (a PR that predates this
// code, or a fresh PR), everything submitted before the issue's latest run
// start is baselined as seen and written immediately: feedback from before
// that run is assumed handled by whoever was supervising, and feedback after
// it is exactly what the agent has not seen. With no run on record at all
// there is nothing to anchor on, so everything visible is baselined. Writing
// the baseline right away keeps a later run (a CI-fix relaunch, say) from
// moving the anchor past a review that was never forwarded.
func (r *Runner) pollPRReviews(ctx context.Context, st *meta.Store, prNumber int) (prReviewFeedback, error) {
	var out prReviewFeedback
	lister, ok := r.Tracker.(tracker.ReviewFeedbackLister)
	if !ok {
		return out, nil
	}
	items, err := lister.ListPRReviewFeedback(ctx, prNumber)
	if err != nil {
		return out, fmt.Errorf("list PR #%d reviews: %w", prNumber, err)
	}
	seen, ok, err := readPRReviewSeen(st)
	if err != nil {
		return out, err
	}
	submitted := reviewSubmitTimes(items)
	if !ok {
		start, has, err := st.LatestRunStart()
		if err != nil {
			return out, err
		}
		for _, it := range items {
			t, settled := effectiveSubmitTime(it, submitted)
			if settled && (!has || t.Before(start)) {
				seen.add(it)
			}
		}
		if err := writePRReviewSeen(st, seen); err != nil {
			return out, err
		}
	}
	out.fresh = r.filterNewReviewFeedback(items, &seen, submitted)
	out.seen = &seen
	return out, nil
}

// baselinePRReviewsIfUnset writes the first-sight baseline for an issue whose
// resume is gated (feedback budget or cost cap) without listing its reviews
// on every later tick. Without it the baseline would be taken only once the
// gate lifts — against a newer latest run — and would swallow a review that
// arrived while the gate was closed.
func (r *Runner) baselinePRReviewsIfUnset(ctx context.Context, st *meta.Store, pr *tracker.PR) error {
	if pr == nil {
		return nil
	}
	if _, ok, err := readPRReviewSeen(st); err != nil || ok {
		return err
	}
	_, err := r.pollPRReviews(ctx, st, pr.Number)
	return err
}

// reviewSubmitTimes maps each submitted review's ID to its submit time.
// Pending reviews have none and are left out.
func reviewSubmitTimes(items []tracker.ReviewFeedback) map[int64]time.Time {
	out := map[int64]time.Time{}
	for _, it := range items {
		if it.Kind == tracker.ReviewKindReview && it.State != tracker.ReviewStatePending && !it.SubmittedAt.IsZero() {
			out[it.ID] = it.SubmittedAt
		}
	}
	return out
}

// effectiveSubmitTime is when it became visible to the agent's reviewers: a
// review's submit time, or an inline comment's review's submit time. settled
// is false while that is not known yet — a pending review, or an inline
// comment whose review is not in this listing (still pending, or submitted
// between the two requests). Unsettled items are neither forwarded nor marked
// seen, so they are picked up once their review shows up.
func effectiveSubmitTime(it tracker.ReviewFeedback, submitted map[int64]time.Time) (time.Time, bool) {
	if it.Kind == tracker.ReviewKindComment {
		if it.ReviewID == 0 {
			return it.CreatedAt, true
		}
		t, ok := submitted[it.ReviewID]
		return t, ok
	}
	t, ok := submitted[it.ID]
	return t, ok
}

// filterNewReviewFeedback returns the unseen, settled items that carry
// something for the agent to act on, and marks every unseen settled item as
// seen whether or not it is forwarded.
//
// Dropped (but marked seen): authors outside the allowlist (the same gate
// conversation comments get), the loop's own account and notes, dismissed
// reviews, approvals, and reviews with no body unless they request changes.
// An approval is the reviewer saying the work is done; resuming the agent to
// "address" it would at best waste a round and at worst push a commit that
// dismisses the approval. A bare "commented" review is just the envelope
// GitHub wraps inline comments in, and those comments arrive on their own. A
// body-less "changes requested" is still a verdict, so it is forwarded with a
// pointer to the inline threads.
func (r *Runner) filterNewReviewFeedback(items []tracker.ReviewFeedback, seen *prReviewSeen, submitted map[int64]time.Time) []tracker.ReviewFeedback {
	bot := strings.TrimSpace(r.Repo.Config.BotUsername)
	var out []tracker.ReviewFeedback
	for _, it := range items {
		if seen.has(it) {
			continue
		}
		if _, settled := effectiveSubmitTime(it, submitted); !settled {
			continue
		}
		seen.add(it)
		if it.FromSelf || (bot != "" && strings.EqualFold(it.Author, bot)) || !r.loginAllowed(it.Author) {
			continue
		}
		body := strings.TrimSpace(it.Body)
		if strings.HasPrefix(body, agentloopCommentPrefix) {
			continue
		}
		if it.Kind == tracker.ReviewKindReview {
			switch it.State {
			case tracker.ReviewStateDismissed, tracker.ReviewStateApproved:
				continue
			}
			if body == "" && it.State != tracker.ReviewStateChangesRequested {
				continue
			}
		} else if body == "" {
			continue
		}
		out = append(out, it)
	}
	return out
}

// writeReviewFeedbackBody appends the review section of a PR-feedback prompt.
// n continues the numbering of the comments written before it.
func writeReviewFeedbackBody(sb *strings.Builder, items []tracker.ReviewFeedback, n, total int) {
	for _, it := range items {
		n++
		body := strings.TrimSpace(it.Body)
		if it.Kind == tracker.ReviewKindComment {
			where := it.Path
			if it.Line > 0 {
				where = fmt.Sprintf("%s:%d", it.Path, it.Line)
			}
			fmt.Fprintf(sb, "### Comment %d by @%s (inline review comment on %s)\n\n%s\n", n, it.Author, where, body)
		} else {
			if body == "" {
				body = "(No summary text. Changes were requested; see the inline review comments on the pull request.)"
			}
			fmt.Fprintf(sb, "### Comment %d by @%s (pull request review: %s)\n\n%s\n", n, it.Author, reviewStateLabel(it.State), body)
		}
		if n < total {
			sb.WriteString("\n")
		}
	}
}

func reviewStateLabel(state string) string {
	if state == tracker.ReviewStateChangesRequested {
		return "changes requested"
	}
	return "commented"
}

// readPRReviewSeen loads prReviewSeenKey, reporting whether it was set. A
// corrupt value reads as unset so the issue is re-baselined rather than
// replaying every review.
func readPRReviewSeen(st *meta.Store) (prReviewSeen, bool, error) {
	var s prReviewSeen
	v, ok, err := st.Get(prReviewSeenKey)
	if err != nil || !ok {
		return s, false, err
	}
	if err := json.Unmarshal([]byte(v), &s); err != nil {
		return prReviewSeen{}, false, nil
	}
	return s, true, nil
}

func writePRReviewSeen(st *meta.Store, s prReviewSeen) error {
	slices.Sort(s.Reviews)
	slices.Sort(s.Comments)
	if s.Reviews == nil {
		s.Reviews = []int64{}
	}
	if s.Comments == nil {
		s.Comments = []int64{}
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return st.Set(prReviewSeenKey, string(b))
}
