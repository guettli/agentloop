package loop

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/tracker"
)

// prReviewLastIDKey and prReviewCommentLastIDKey are the PR-review
// counterparts of prFeedbackLastIDKey (issue #1432): the highest submitted
// review ID and inline review-comment ID already forwarded to the agent or
// baselined. Reviews, inline comments and conversation comments are three
// separate ID sequences on the forge, so each needs its own watermark — a
// shared max would skip whichever sequence runs lower. Like
// prFeedbackLastIDKey they are not reset by cleanup.
const (
	prReviewLastIDKey        = "pr-review-last-id"
	prReviewCommentLastIDKey = "pr-review-comment-last-id"
)

// prReviewFeedback is the review feedback a poll found, plus the watermarks to
// persist once it has been forwarded.
type prReviewFeedback struct {
	fresh      []tracker.ReviewFeedback
	reviewMax  int64
	commentMax int64
	// hasListing is false when the tracker cannot list reviews; the
	// watermarks are then left alone.
	hasListing bool
}

// pollPRReviews lists PR prNumber's submitted reviews and inline review
// comments and returns those newer than the stored watermarks. A tracker that
// cannot list reviews reports none.
//
// The first time an issue is seen with no watermark (a PR that predates this
// code, or a fresh PR), the watermark is baselined at the issue's latest run
// start and written immediately: feedback submitted before that run is
// assumed handled by whoever was supervising, and feedback after it is
// exactly what the agent has not seen. Persisting the baseline right away
// keeps a later run (a CI-fix relaunch, say) from moving it past a review
// that was never forwarded.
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
	out.hasListing = true
	reviewLast, reviewOK, err := readInt64Key(st, prReviewLastIDKey)
	if err != nil {
		return out, err
	}
	commentLast, commentOK, err := readInt64Key(st, prReviewCommentLastIDKey)
	if err != nil {
		return out, err
	}
	if !reviewOK || !commentOK {
		start, has, err := st.LatestRunStart()
		if err != nil {
			return out, err
		}
		if !has {
			start = time.Time{}
		}
		if !reviewOK {
			reviewLast = baselineReviewID(items, tracker.ReviewKindReview, start)
			if err := st.Set(prReviewLastIDKey, strconv.FormatInt(reviewLast, 10)); err != nil {
				return out, err
			}
		}
		if !commentOK {
			commentLast = baselineReviewID(items, tracker.ReviewKindComment, start)
			if err := st.Set(prReviewCommentLastIDKey, strconv.FormatInt(commentLast, 10)); err != nil {
				return out, err
			}
		}
	}
	out.fresh, out.reviewMax, out.commentMax = filterNewReviewFeedback(items, reviewLast, commentLast, r.loginAllowed)
	return out, nil
}

// baselineReviewID is the highest ID of kind created before t: everything up
// to it counts as already seen. A zero t (no run recorded) baselines at 0.
func baselineReviewID(items []tracker.ReviewFeedback, kind tracker.ReviewFeedbackKind, t time.Time) int64 {
	var maxID int64
	if t.IsZero() {
		return 0
	}
	for _, it := range items {
		if it.Kind == kind && it.CreatedAt.Before(t) && it.ID > maxID {
			maxID = it.ID
		}
	}
	return maxID
}

// filterNewReviewFeedback selects reviews and inline comments above their
// watermark that carry something for the agent to act on, and returns the
// new watermark per kind (the max ID seen, forwarded or not).
//
// Dropped: authors outside the allowlist (the same gate conversation
// comments get), agentloop's own notes, pending (unsubmitted) and dismissed
// reviews, and reviews with no body unless they request changes. An
// approval or a bare "commented" review with no text is not feedback — the
// latter is just the envelope GitHub wraps inline comments in, and those
// comments arrive on their own. A body-less "changes requested" is still a
// verdict, so it is forwarded with a note to read the inline threads.
func filterNewReviewFeedback(items []tracker.ReviewFeedback, reviewLast, commentLast int64, allowed func(string) bool) ([]tracker.ReviewFeedback, int64, int64) {
	var out []tracker.ReviewFeedback
	reviewMax, commentMax := reviewLast, commentLast
	for _, it := range items {
		last := reviewLast
		if it.Kind == tracker.ReviewKindComment {
			last = commentLast
			if it.ID > commentMax {
				commentMax = it.ID
			}
		} else if it.ID > reviewMax {
			reviewMax = it.ID
		}
		if it.ID <= last || !allowed(it.Author) {
			continue
		}
		body := strings.TrimSpace(it.Body)
		if strings.HasPrefix(body, agentloopCommentPrefix) {
			continue
		}
		if it.Kind == tracker.ReviewKindReview {
			switch it.State {
			case tracker.ReviewStatePending, tracker.ReviewStateDismissed:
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
	return out, reviewMax, commentMax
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
	switch state {
	case tracker.ReviewStateChangesRequested:
		return "changes requested"
	case tracker.ReviewStateApproved:
		return "approved"
	default:
		return "commented"
	}
}

// readInt64Key reads an integer meta key, reporting whether it was set. A
// corrupt value reads as an unset key so it is re-baselined, not trusted.
func readInt64Key(st *meta.Store, key string) (int64, bool, error) {
	v, ok, err := st.Get(key)
	if err != nil || !ok {
		return 0, false, err
	}
	id, perr := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if perr != nil {
		return 0, false, nil
	}
	return id, true, nil
}
