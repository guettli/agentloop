package loop

// The supervisor-feedback lane closes the "I commented and nothing happened"
// gap on escalated issues (issue #1052). An issue carrying SupervisorLabel is
// globally excluded from the label state machine, and the @-mention answer
// lane skips it too, so a plain comment left by a human previously fell
// through every lane silently. This pass watches SupervisorLabel issues and,
// on the first new allowlisted comment after an escalation, posts a single
// explanatory reply telling the commenter the issue is paused and how to
// resume it.
//
// The reply is once-per-escalation: later comments in the same escalation stay
// quiet so a supervisor and reporter can discuss without agentloop chiming in
// on every message. Leaving the open-and-SupervisorLabel set -- the label is
// removed, or the issue is closed -- clears the per-issue marks so a fresh
// escalation re-arms the reply (mirrors notifySupervisor).

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/meta"
)

// supervisorReplyBaselineKey is the per-issue meta key recording the maximum
// forges.Comment ID present when the current escalation was first observed.
// Only comments newer than this baseline can trigger the explanatory reply,
// so pre-existing comments on an already-escalated issue (including on the
// first deploy of this feature) do not draw a retroactive reply. Cleared as
// soon as the issue leaves SupervisorLabel so a fresh escalation re-baselines.
const supervisorReplyBaselineKey = "supervisor-reply-baseline"

// supervisorRepliedKey is the per-issue meta key set once the explanatory
// reply has been posted for the current sojourn in SupervisorLabel. It caps
// the lane at one reply per escalation. Cleared when the issue leaves the
// label so the next escalation replies again.
const supervisorRepliedKey = "supervisor-replied"

// pollSupervisorFeedback runs once per tick after every prompt has been
// processed. It walks issues carrying SupervisorLabel and, when an allowlisted
// human has left a new comment since the escalation baseline, posts one
// explanatory reply. Issues that have left the label since the last tick get
// their per-issue marks cleared so a future escalation re-arms.
//
// Errors are collected rather than fatal so a forge hiccup on this scan cannot
// block the rest of the tick.
func (r *Runner) pollSupervisorFeedback(ctx context.Context) error {
	issues, err := r.Tracker.ListIssuesByLabel(ctx, SupervisorLabel, false)
	if err != nil {
		return fmt.Errorf("list %q: %w", SupervisorLabel, err)
	}
	seen := map[int]bool{}
	var errs []error
	for _, issue := range issues {
		seen[issue.Number] = true
		if err := r.pollSupervisorFeedbackOne(ctx, issue); err != nil {
			errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
		}
	}
	if err := r.clearStaleSupervisorReplyMarks(seen); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// pollSupervisorFeedbackOne handles one SupervisorLabel issue. The first tick
// that sees an escalation records a baseline (the max existing comment ID) and
// returns without replying; a later allowlisted comment past that baseline
// draws exactly one reply. A closed issue is skipped — resuming or nudging a
// closed escalation is never desired.
func (r *Runner) pollSupervisorFeedbackOne(ctx context.Context, issue forges.Issue) error {
	if issue.State == "closed" {
		return nil
	}
	n := issue.Number
	st := r.store(n)

	comments, err := r.Tracker.ListIssueComments(ctx, n)
	if err != nil {
		return err
	}

	baseline, hasBaseline, err := readSupervisorReplyBaseline(st)
	if err != nil {
		return err
	}
	fresh, maxID := filterNewFeedbackComments(comments, baseline, r.loginAllowed)

	// First sight of this escalation: baseline the current max comment ID so
	// pre-existing comments never trigger a retroactive reply, then wait for a
	// genuinely new comment on a later tick.
	if !hasBaseline {
		return st.Set(supervisorReplyBaselineKey, strconv.FormatInt(maxID, 10))
	}

	// Already replied for this escalation: stay quiet so the thread is not
	// spammed while the supervisor and reporter discuss.
	if _, replied, err := st.Get(supervisorRepliedKey); err != nil {
		return err
	} else if replied {
		return nil
	}

	if len(fresh) == 0 {
		return nil // no new allowlisted comment yet
	}

	if err := r.Tracker.CreateComment(ctx, n, r.supervisorFeedbackReply(newestByID(fresh))); err != nil {
		return err
	}
	r.stats.supervisorRepliesPosted++
	return st.Set(supervisorRepliedKey, r.now().UTC().Format("20060102T150405Z"))
}

// supervisorFeedbackReply builds the one-time explanatory reply. It begins
// with agentloopCommentPrefix so the feedback and mention scanners never treat
// it as fresh input, and addresses the commenter directly. When a bot username
// is configured it also points at the @-mention answer lane as a way to ask a
// question without resuming.
func (r *Runner) supervisorFeedbackReply(c forges.Comment) string {
	var sb strings.Builder
	fmt.Fprintf(&sb,
		"%s @%s — this issue carries the `%s` label, so it is paused: agentloop "+
			"has escalated it to a human supervisor and will not run an agent on it "+
			"until the label is removed.\n\n"+
			"To resume automated work, remove the `%s` label. agentloop then restores "+
			"the issue's actionable `loop/*` label and picks it up on the next tick.",
		agentloopCommentPrefix, c.Author.Login, SupervisorLabel, SupervisorLabel)
	if bot := strings.TrimSpace(r.Repo.Config.BotUsername); bot != "" {
		fmt.Fprintf(&sb,
			"\n\nTo ask a question without resuming, mention `@%s` in a comment and an "+
				"agent will reply.",
			bot)
	}
	return sb.String()
}

// newestByID returns the comment in fresh with the largest ID (the most recent
// comment). fresh is guaranteed non-empty by the caller.
func newestByID(fresh []forges.Comment) forges.Comment {
	c := fresh[0]
	for _, x := range fresh[1:] {
		if x.ID > c.ID {
			c = x
		}
	}
	return c
}

// readSupervisorReplyBaseline returns the persisted escalation baseline comment
// ID and whether the key exists yet. A corrupt value is treated as 0 but still
// counts as present, so a garbled key does not re-baseline forever.
func readSupervisorReplyBaseline(st *meta.Store) (int64, bool, error) {
	v, ok, err := st.Get(supervisorReplyBaselineKey)
	if err != nil {
		return 0, false, err
	}
	if !ok {
		return 0, false, nil
	}
	id, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return 0, true, nil // treat corrupt value as zero, key still present
	}
	return id, true, nil
}

// clearStaleSupervisorReplyMarks drops the per-issue reply marks from every
// meta directory whose issue is no longer in SupervisorLabel, so a human who
// resolves an escalation and later re-escalates the same issue gets a fresh
// reply rather than a silently-suppressed one.
func (r *Runner) clearStaleSupervisorReplyMarks(stillFlagged map[int]bool) error {
	numbers, err := listMetaIssueNumbers(r.IssuesDir)
	if err != nil {
		return err
	}
	var errs []error
	for _, n := range numbers {
		if stillFlagged[n] {
			continue
		}
		st := r.store(n)
		for _, key := range []string{supervisorReplyBaselineKey, supervisorRepliedKey} {
			if _, ok, err := st.Get(key); err != nil {
				errs = append(errs, fmt.Errorf("issue %d: read %s: %w", n, key, err))
				continue
			} else if !ok {
				continue
			}
			if err := st.Delete(key); err != nil {
				errs = append(errs, fmt.Errorf("issue %d: clear %s: %w", n, key, err))
			}
		}
	}
	return errors.Join(errs...)
}
