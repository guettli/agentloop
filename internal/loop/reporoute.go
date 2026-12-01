package loop

// The repo-routing lane (issue #1047) offers to move an issue that was filed
// in the wrong repository to the matching one among the repos configured in
// this AgentLoop instance. It is independent of the label state machine, like
// the mention-answer lane it is modelled on:
//
//   - detectRepoRouting dispatches a detection agent for a fresh, unrouted,
//     allowlisted issue. The agent is given the issue text and the list of the
//     OTHER configured repos and emits a loop-route marker naming the best
//     match (or "keep").
//   - finalizeRepoRoutingRuns reads a finished detection run and, when a better
//     repo was found, posts a comment asking the author to confirm and parks
//     the issue under RepoMoveProposedLabel.
//   - resumeRepoMoves watches a parked issue for the author's reply and either
//     transfers the issue (a "yes") or clears the park (a "no").
//
// Candidate destinations come SOLELY from Runner.RepoRoutingTargets (the other
// configured repos, threaded in by the scheduler), which is what enforces
// "only configured repos, never an arbitrary repo the forge token can see".
// The lane is off unless Config.RepoRoutingEnabled is set AND there is at least
// one same-host sibling to move to.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/clone"
	"github.com/guettli/agentloop/internal/gitcred"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/tracker"
)

// RepoMoveProposedLabel marks an issue the repo-routing lane has proposed
// moving to another repo and is waiting for the author to confirm. It lives
// OUTSIDE the loop/ namespace on purpose (like RepoCheckReportLabel): a loop/*
// marker would trip the single-loop-label invariant and be stripped by the
// state machine. As a plain label it rides along untouched and lets
// resumeRepoMoves find every parked issue with one ListIssuesByLabel call.
const RepoMoveProposedLabel = "repo-move-proposed"

// repoMoveProposedLabelDesc is the description EnsureLabel gives the parked
// label the first time the lane proposes a move.
const repoMoveProposedLabelDesc = "agentloop proposed moving this issue to another configured repo; awaiting the author's yes/no."

// repo-routing per-issue meta keys. FIXED names (not run-id suffixed) so
// cleanup can delete them without knowing the run.
const (
	// repoRouteCheckedKey is set once an issue has been evaluated (and either
	// left in place or resolved), so the lane never re-evaluates it.
	repoRouteCheckedKey = "repo-route-checked"
	// repoRoutePendingKey holds the JSON candidate snapshot for an in-flight
	// detection run so finalize maps the emitted move-N index back to a repo
	// deterministically even if the configured set changed mid-flight.
	repoRoutePendingKey = "repo-route-pending"
	// repoRouteProposalKey holds the JSON parked-proposal state while the lane
	// waits for the author to confirm the move.
	repoRouteProposalKey = "repo-route-proposal"
	// repoRouteAttemptsKey bounds detection retries for one issue.
	repoRouteAttemptsKey = "repo-route-attempts"
)

// repoRouteLockName is the file inside metaDir that holds the lock for a
// repo-routing detection run, kept separate from agent.lock and answer.lock so
// the three lanes never interfere.
const repoRouteLockName = "repo-route.lock"

// repoRouteMaxAttempts bounds how many times a failing detection run is retried
// before the issue is marked checked and left alone.
const repoRouteMaxAttempts = 3

// routingCandidate is one resolved move target: a configured sibling repo on
// the same forge host as this loop's repo.
type routingCandidate struct {
	Name    string `json:"name"`
	RepoURL string `json:"repoURL"`
	Domain  string `json:"domain"`
	Owner   string `json:"owner"`
	Repo    string `json:"repo"`
}

// repoRouteProposal is the parked-awaiting-confirmation state.
type repoRouteProposal struct {
	Target         routingCandidate `json:"target"`
	Author         string           `json:"author"`
	AfterCommentID int64            `json:"afterCommentID"`
}

// repoRoutePending is the in-flight-detection state: the candidate list shown
// to the agent, index-aligned with the move-N tokens in the prompt.
type repoRoutePending struct {
	Candidates []routingCandidate `json:"candidates"`
}

// repoRoutingActive reports whether the lane should run this tick: it is opted
// in AND there is at least one same-host sibling repo to move to.
func (r *Runner) repoRoutingActive() bool {
	return r.Repo.Config.RepoRoutingEnabled && len(r.routingCandidates()) > 0
}

// routingCandidates returns the move targets for this loop: every configured
// sibling repo that lives on the SAME forge host as this loop's repo (GitHub's
// transferIssue only moves within one host). A sibling whose URL does not parse
// or is on a different host is skipped. The result is the whole allow-set the
// lane will ever consider, so nothing outside the configured repos can be a
// destination.
func (r *Runner) routingCandidates() []routingCandidate {
	selfDomain, _, _, err := forges.ParseRepoURL(r.Repo.Config.RepoURL)
	if err != nil {
		return nil
	}
	var out []routingCandidate
	for _, t := range r.RepoRoutingTargets {
		domain, owner, repo, err := forges.ParseRepoURL(t.RepoURL)
		if err != nil || domain != selfDomain {
			continue
		}
		out = append(out, routingCandidate{
			Name:    t.Name,
			RepoURL: t.RepoURL,
			Domain:  domain,
			Owner:   owner,
			Repo:    repo,
		})
	}
	return out
}

// scanRepoRouting is invoked from Runner.Run after the prompts have been
// processed. It finalizes finished detection runs, resumes parked issues on a
// human reply, and dispatches detection for a fresh candidate. Errors are
// collected rather than fatal so a forge hiccup cannot block the rest of the
// tick.
func (r *Runner) scanRepoRouting(ctx context.Context) error {
	if !r.repoRoutingActive() {
		return nil
	}
	var errs []error
	if err := r.finalizeRepoRoutingRuns(ctx); err != nil {
		errs = append(errs, fmt.Errorf("finalize repo-routing: %w", err))
	}
	if err := r.resumeRepoMoves(ctx); err != nil {
		errs = append(errs, fmt.Errorf("resume repo moves: %w", err))
	}
	if err := r.detectRepoRouting(ctx); err != nil {
		errs = append(errs, fmt.Errorf("detect repo-routing: %w", err))
	}
	return errors.Join(errs...)
}

// detectRepoRouting dispatches at most one detection run per tick for the
// oldest fresh candidate issue: an open, allowlisted issue that carries no
// loop/* label (not in a workflow), is not already parked, and has not been
// checked. Bounding to one dispatch per tick keeps the LLM cost predictable on
// a repo with a large backlog; freshly-opened issues (OpenedIssues) are visited
// first so a just-filed wrong-repo issue is routed promptly.
func (r *Runner) detectRepoRouting(ctx context.Context) error {
	issues, err := r.Tracker.ListIssues(ctx, true)
	if err != nil {
		return fmt.Errorf("list issues: %w", err)
	}
	sortByPriority(issues, r.OpenedIssues)
	for _, issue := range issues {
		if !r.routingDetectable(issue) {
			continue
		}
		st := r.store(issue.Number)
		if checked, _, err := st.Get(repoRouteCheckedKey); err != nil {
			return err
		} else if checked != "" {
			continue
		}
		dispatched, err := r.dispatchRepoRoutingDetection(ctx, issue)
		if err != nil {
			return fmt.Errorf("issue %d: %w", issue.Number, err)
		}
		if dispatched {
			return nil // one detection per tick
		}
	}
	return nil
}

// routingDetectable reports whether issue is a fresh candidate for detection:
// open, from an allowlisted author, not escalated, not already in a loop/*
// workflow, and not already parked awaiting a move.
func (r *Runner) routingDetectable(issue forges.Issue) bool {
	if issue.State != "open" {
		return false
	}
	if !r.authorAllowed(issue) {
		return false
	}
	if hasLabel(issue, SupervisorLabel) {
		return false
	}
	if hasLabel(issue, RepoMoveProposedLabel) {
		return false
	}
	if len(loopLabels(issue)) > 0 {
		return false
	}
	return true
}

// dispatchRepoRoutingDetection starts a detection agent for issue, mirroring
// dispatchAnswer. It returns true when a run was actually dispatched. A live
// detection lock, or a run already at the retry cap, returns false without
// dispatching so the caller moves on to the next candidate.
func (r *Runner) dispatchRepoRoutingDetection(ctx context.Context, issue forges.Issue) (bool, error) {
	n := issue.Number
	if _, live, err := r.isHeldLive(r.repoRouteLockPath(n)); err != nil {
		return false, err
	} else if live {
		return false, nil
	}

	st := r.store(n)
	attempts, err := readIntKey(st, repoRouteAttemptsKey)
	if err != nil {
		return false, err
	}
	if attempts >= repoRouteMaxAttempts {
		// Persistently failing detection: stop trying and leave the issue here.
		return false, st.Set(repoRouteCheckedKey, "1")
	}

	candidates := r.routingCandidates()
	if len(candidates) == 0 {
		return false, nil
	}

	// A working clone gives the detection agent the repo's own context (README,
	// docs) when weighing whether the issue belongs elsewhere. Gate on the
	// branch head only (empty SHA), exactly like the answer lane.
	if err := r.ensureCloneAtSHA(ctx, n, ""); err != nil {
		if isMirrorLag(err) {
			return false, nil // retry next tick without consuming an attempt
		}
		return false, err
	}
	if r.HelperCmd != "" {
		if err := gitcred.Install(ctx, r.cloneDir(n), r.workerHelper()); err != nil {
			return false, err
		}
	}
	if err := clone.ActivatePreCommit(ctx, r.cloneDir(n)); err != nil {
		return false, err
	}

	runDir, err := st.CreateRun(r.now())
	if err != nil {
		return false, err
	}
	body := buildRepoRoutingPrompt(r.Repo.Name, r.Repo.Config.RepoURL, issue, candidates)
	promptPath, err := writeRunPrompt(runDir, body, issue, r.Repo.Config.AllowedAuthors())
	if err != nil {
		return false, err
	}

	pending := repoRoutePending{Candidates: candidates}
	if enc, err := json.Marshal(pending); err == nil {
		if err := st.Set(repoRoutePendingKey, string(enc)); err != nil {
			return false, err
		}
	}

	info, err := r.dispatch(ctx, issueToAgent(issue), agent.StartSpec{
		Bin:         r.Bin,
		Config:      r.acpxFor(ctx, nil, issue),
		CloneDir:    r.cloneDir(n),
		Session:     r.repoRouteSessionName(n),
		PromptPath:  promptPath,
		OutputPath:  filepath.Join(runDir, agent.OutputFile),
		StderrPath:  filepath.Join(runDir, agent.StderrFile),
		TimeoutSecs: 0,
		Kind:        agent.KindRepoRoute,
	})
	if err != nil {
		return false, err
	}
	if err := lock.Write(r.repoRouteLockPath(n), info); err != nil {
		return false, err
	}
	if err := st.Set(repoRouteAttemptsKey, strconv.Itoa(attempts+1)); err != nil {
		slog.ErrorContext(ctx, "bump repo-route attempt counter failed",
			"component", "reporoute", "issue", n, "err", err)
	}
	return true, nil
}

// finalizeRepoRoutingRuns sweeps every per-issue meta dir for a finished
// detection run and acts on its verdict: propose a move (park + comment) or
// mark the issue checked. Errors are collected per issue so one failure cannot
// block the rest.
func (r *Runner) finalizeRepoRoutingRuns(ctx context.Context) error {
	entries, err := readMetaDirs(r.IssuesDir)
	if err != nil {
		return err
	}
	var errs []error
	for _, n := range entries {
		if err := r.finalizeRepoRoutingRun(ctx, n); err != nil {
			errs = append(errs, fmt.Errorf("issue %d: %w", n, err))
		}
	}
	return errors.Join(errs...)
}

// finalizeRepoRoutingRun inspects one issue's detection lock. If the owner has
// exited, it reads the run result and either proposes a move or marks the issue
// checked. Missing state is a silent no-op so the sweep can run every tick.
func (r *Runner) finalizeRepoRoutingRun(ctx context.Context, n int) error {
	info, ok, err := lock.Read(r.repoRouteLockPath(n))
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	if r.live(info) {
		return nil
	}

	st := r.store(n)
	runDir, hasRun, err := st.LatestRunDir()
	if err != nil {
		return err
	}
	if !hasRun {
		_ = lock.Release(r.repoRouteLockPath(n))
		_ = st.Delete(repoRoutePendingKey)
		return nil
	}
	res, err := agent.ReadResult(runDir)
	if err != nil || !res.Success {
		// Transient failure: leave the attempt counter as-is so detection is
		// retried on a later tick (capped by repoRouteMaxAttempts).
		_ = lock.Release(r.repoRouteLockPath(n))
		_ = st.Delete(repoRoutePendingKey)
		r.cleanupWorker(ctx, info, n)
		return nil
	}

	var pending repoRoutePending
	if v, ok, _ := st.Get(repoRoutePendingKey); ok && v != "" {
		_ = json.Unmarshal([]byte(v), &pending)
	}
	idx, keep := repoRouteDecision(res.Route, len(pending.Candidates))

	_ = lock.Release(r.repoRouteLockPath(n))
	_ = st.Delete(repoRoutePendingKey)
	r.cleanupWorker(ctx, info, n)

	if keep {
		return st.Set(repoRouteCheckedKey, "1")
	}
	target := pending.Candidates[idx-1]
	reason := strings.TrimSpace(res.Text)
	// The justification IS the deliverable the author is asked to confirm, so a
	// proposal whose reason is leaked tool-call framing must not be posted
	// (issue #1413). Mark the issue checked so detection does not loop on it,
	// and say so on the issue — skipping the check silently is exactly the
	// failure mode #1413 is about.
	if leaked := leakedToolMarkup(reason); leaked != "" {
		slog.ErrorContext(ctx, "repo-route proposal rejected", "component", "reporoute",
			"issue", n, "reason", leakedMarkupReason(leaked))
		if err := st.Set(repoRouteCheckedKey, "1"); err != nil {
			return err
		}
		return r.Tracker.CreateComment(ctx, n, fmt.Sprintf(
			"%s the repo-routing check produced malformed output — it leaked raw tool-call markup (`%s`) instead of a justification — so no move was proposed and this issue stays where it is.",
			agentloopCommentPrefix, leaked))
	}
	return r.proposeRepoMove(ctx, n, target, reason)
}

// proposeRepoMove posts the confirmation comment and parks the issue: it stores
// the proposal (with the current max comment ID so only later replies count as
// confirmations) and adds RepoMoveProposedLabel.
func (r *Runner) proposeRepoMove(ctx context.Context, n int, target routingCandidate, reason string) error {
	issue, err := r.Tracker.GetIssue(ctx, n)
	if err != nil {
		if errors.Is(err, forges.ErrNotFound) {
			return nil
		}
		return err
	}
	maxID, err := r.maxCommentID(ctx, n)
	if err != nil {
		return err
	}
	st := r.store(n)
	prop := repoRouteProposal{
		Target:         target,
		Author:         issue.Author.Login,
		AfterCommentID: maxID,
	}
	enc, err := json.Marshal(prop)
	if err != nil {
		return err
	}
	if err := st.Set(repoRouteProposalKey, string(enc)); err != nil {
		return err
	}
	if err := r.Tracker.EnsureLabel(ctx, RepoMoveProposedLabel, repoMoveProposedLabelDesc); err != nil {
		return err
	}
	if err := r.Tracker.SetLabels(ctx, n, appendLabel(labelNames(issue), RepoMoveProposedLabel)); err != nil {
		return err
	}
	body := buildRepoMovePrompt(issue.Author.Login, target, reason)
	return r.Tracker.CreateComment(ctx, n, body)
}

// resumeRepoMoves walks every parked issue and, on a fresh allowlisted reply,
// either transfers it (a "yes") or clears the park (a "no"). A silent tail (no
// reply, or an ambiguous one) leaves the issue parked for a later tick.
func (r *Runner) resumeRepoMoves(ctx context.Context) error {
	issues, err := r.Tracker.ListIssuesByLabel(ctx, RepoMoveProposedLabel, true)
	if err != nil {
		return fmt.Errorf("list %q: %w", RepoMoveProposedLabel, err)
	}
	var errs []error
	for _, issue := range issues {
		if err := r.resumeOneRepoMove(ctx, issue); err != nil {
			errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
		}
	}
	return errors.Join(errs...)
}

// resumeOneRepoMove handles one parked issue.
func (r *Runner) resumeOneRepoMove(ctx context.Context, issue forges.Issue) error {
	n := issue.Number
	if hasLabel(issue, SupervisorLabel) {
		return nil
	}
	st := r.store(n)
	v, ok, err := st.Get(repoRouteProposalKey)
	if err != nil {
		return err
	}
	if !ok || v == "" {
		// Parked label without a proposal (e.g. wiped meta): recover by
		// clearing the label so the issue is not stuck.
		return r.clearRepoMovePark(ctx, issue)
	}
	var prop repoRouteProposal
	if err := json.Unmarshal([]byte(v), &prop); err != nil {
		return r.clearRepoMovePark(ctx, issue)
	}

	comments, err := r.Tracker.ListIssueComments(ctx, n)
	if err != nil {
		return err
	}
	fresh, _ := filterNewFeedbackComments(comments, prop.AfterCommentID, r.loginAllowed)
	if len(fresh) == 0 {
		return nil // still waiting for the author
	}
	reply := oldestByID(fresh)
	yes, no := parseConfirmation(reply.Body)
	switch {
	case yes:
		return r.performRepoMove(ctx, issue, prop, reply.Author.Login)
	case no:
		if err := r.Tracker.CreateComment(ctx, n,
			fmt.Sprintf("%s Keeping this issue here as requested by @%s.", agentloopCommentPrefix, reply.Author.Login)); err != nil {
			return err
		}
		_ = st.Delete(repoRouteProposalKey)
		if err := r.clearRepoMovePark(ctx, issue); err != nil {
			return err
		}
		return st.Set(repoRouteCheckedKey, "1")
	default:
		// Ambiguous reply: nudge once and keep waiting. Advance the proposal's
		// cursor past this comment so the same nudge is not repeated.
		if err := r.Tracker.CreateComment(ctx, n,
			fmt.Sprintf("%s @%s — reply `yes` to move this issue to `%s`, or `no` to keep it here.",
				agentloopCommentPrefix, reply.Author.Login, prop.Target.Name)); err != nil {
			return err
		}
		prop.AfterCommentID = maxCommentIDOf(comments)
		enc, err := json.Marshal(prop)
		if err != nil {
			return err
		}
		return st.Set(repoRouteProposalKey, string(enc))
	}
}

// performRepoMove transfers the issue to the confirmed target repo. It drops
// the park label and leaves a provenance comment BEFORE the transfer (once the
// issue moves, this repo's client can no longer write to it). A forge without
// transfer support, or a rejected transfer, is reported as a "move it by hand"
// comment.
func (r *Runner) performRepoMove(ctx context.Context, issue forges.Issue, prop repoRouteProposal, confirmedBy string) error {
	n := issue.Number
	st := r.store(n)
	// Drop the park label first so it does not travel with the issue to the
	// target repo on a successful transfer.
	if err := r.Tracker.SetLabels(ctx, n, removeLabel(labelNames(issue), RepoMoveProposedLabel)); err != nil {
		return err
	}
	provenance := fmt.Sprintf(
		"%s Moving this issue to `%s` (%s), confirmed by @%s.",
		agentloopCommentPrefix, prop.Target.Name, prop.Target.RepoURL, confirmedBy)
	if err := r.Tracker.CreateComment(ctx, n, provenance); err != nil {
		return err
	}

	newURL, err := r.Tracker.TransferIssue(ctx, n, prop.Target.Owner, prop.Target.Repo)
	if err != nil {
		reason := "the transfer was rejected"
		if errors.Is(err, tracker.ErrTransferUnsupported) {
			reason = "this forge does not support moving issues automatically"
		}
		note := fmt.Sprintf(
			"%s I could not move this issue automatically (%s). Please move it to `%s` (%s) by hand.",
			agentloopCommentPrefix, reason, prop.Target.Name, prop.Target.RepoURL)
		if cerr := r.Tracker.CreateComment(ctx, n, note); cerr != nil {
			slog.ErrorContext(ctx, "post manual-move note failed",
				"component", "reporoute", "issue", n, "err", cerr)
		}
		_ = st.Delete(repoRouteProposalKey)
		_ = st.Set(repoRouteCheckedKey, "1")
		slog.WarnContext(ctx, "repo-routing move failed",
			"component", "reporoute", "loop", r.Repo.Name, "issue", n,
			"target", prop.Target.Name, "err", err)
		return nil
	}
	slog.InfoContext(ctx, "repo-routing moved issue",
		"component", "reporoute", "loop", r.Repo.Name, "issue", n,
		"target", prop.Target.Name, "new_url", newURL)
	_ = st.Delete(repoRouteProposalKey)
	_ = st.Set(repoRouteCheckedKey, "1")
	return nil
}

// clearRepoMovePark removes RepoMoveProposedLabel from issue, preserving every
// other label.
func (r *Runner) clearRepoMovePark(ctx context.Context, issue forges.Issue) error {
	return r.Tracker.SetLabels(ctx, issue.Number, removeLabel(labelNames(issue), RepoMoveProposedLabel))
}

// cleanupWorker best-effort removes a finished detection worker Job (mirrors
// finalizeAnswerRun's dispatcher cleanup).
func (r *Runner) cleanupWorker(ctx context.Context, info lock.Info, n int) {
	if info.Match == "" {
		return
	}
	if err := r.dispatcher().Cleanup(ctx, info); err != nil {
		slog.ErrorContext(ctx, "cleanup repo-route worker failed",
			"component", "reporoute", "issue", n, "err", err)
	}
}

// maxCommentID returns the largest comment ID currently on issue n, or 0.
func (r *Runner) maxCommentID(ctx context.Context, n int) (int64, error) {
	comments, err := r.Tracker.ListIssueComments(ctx, n)
	if err != nil {
		return 0, err
	}
	return maxCommentIDOf(comments), nil
}

func maxCommentIDOf(comments []forges.Comment) int64 {
	var maxID int64
	for _, c := range comments {
		if c.ID > maxID {
			maxID = c.ID
		}
	}
	return maxID
}

// repoRouteLockPath returns the detection lock path for issue n.
func (r *Runner) repoRouteLockPath(n int) string {
	return filepath.Join(r.metaDir(n), repoRouteLockName)
}

// repoRouteSessionName is the deterministic acpx session name for the
// repo-routing lane, distinct from the code-flow and answer sessions.
func (r *Runner) repoRouteSessionName(n int) string {
	return fmt.Sprintf("agentloop-%s-issue-%d-reporoute", r.Repo.Name, n)
}

// readIntKey reads an integer-valued meta key, defaulting to 0.
func readIntKey(st *meta.Store, key string) (int, error) {
	v, ok, err := st.Get(key)
	if err != nil {
		return 0, err
	}
	if !ok || strings.TrimSpace(v) == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return 0, nil
	}
	return n, nil
}

// appendLabel returns labels with name added if not already present.
func appendLabel(labels []string, name string) []string {
	for _, l := range labels {
		if l == name {
			return labels
		}
	}
	return append(append([]string(nil), labels...), name)
}

// removeLabel returns labels with name removed, preserving order.
func removeLabel(labels []string, name string) []string {
	out := make([]string, 0, len(labels))
	for _, l := range labels {
		if l == name {
			continue
		}
		out = append(out, l)
	}
	return out
}

// repoRouteDecision maps a detection agent's loop-route token to a verdict. A
// "move-N" token (1 <= N <= count) selects candidate N; "keep", an empty token,
// or anything unrecognised or out of range is a safe "keep" (leave the issue
// here).
func repoRouteDecision(route string, count int) (idx int, keep bool) {
	route = strings.TrimSpace(route)
	if route == "" || strings.EqualFold(route, "keep") {
		return 0, true
	}
	if strings.HasPrefix(route, "move-") {
		if i, err := strconv.Atoi(strings.TrimPrefix(route, "move-")); err == nil && i >= 1 && i <= count {
			return i, false
		}
	}
	return 0, true
}

// parseConfirmation classifies a reply as a yes, a no, or neither, from its
// first word (case-insensitive). Anything else is ambiguous.
func parseConfirmation(body string) (yes, no bool) {
	first := firstWord(body)
	switch first {
	case "yes", "y", "yep", "yeah", "confirm", "confirmed", "move", "ok", "okay", "sure":
		return true, false
	case "no", "n", "nope", "keep", "cancel", "stop", "don't", "dont":
		return false, true
	}
	return false, false
}

// firstWord returns the first whitespace-delimited word of body, lower-cased
// and stripped of a leading @mention and surrounding punctuation.
func firstWord(body string) string {
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, ">") {
			continue // skip blank lines and quoted context
		}
		fields := strings.Fields(line)
		for _, f := range fields {
			if strings.HasPrefix(f, "@") {
				continue // skip a leading @mention
			}
			return strings.ToLower(strings.Trim(f, ".,!?;:`\"'()"))
		}
	}
	return ""
}

// buildRepoRoutingPrompt renders the detection agent's instructions: given the
// issue and the numbered list of candidate repos, decide whether the issue
// belongs in one of them and emit the matching loop-route marker.
func buildRepoRoutingPrompt(currentName, currentURL string, issue forges.Issue, candidates []routingCandidate) string {
	var sb strings.Builder
	fmt.Fprintf(&sb,
		"You are triaging a newly filed issue to check whether it was created in the WRONG repository.\n\n"+
			"This issue was filed in the %q repository (%s). Below is the list of the OTHER repositories "+
			"configured in this AgentLoop instance. Decide whether the issue clearly belongs in ONE of them "+
			"instead of here — for example because it is about that project's code, docs or behaviour.\n\n"+
			"Only ever choose from the numbered list below. If the issue belongs here, or you are not confident "+
			"it belongs elsewhere, keep it here.\n\n"+
			"## Configured repositories\n\n",
		currentName, currentURL)
	for i, c := range candidates {
		fmt.Fprintf(&sb, "%d. %s (%s)\n", i+1, c.Name, c.RepoURL)
	}
	fmt.Fprintf(&sb,
		"\n## Issue #%d: %s\n\n%s\n\n"+
			"## Your answer\n\n"+
			"Write one short sentence explaining your decision, then end your reply with EXACTLY one marker:\n"+
			"- `<!-- loop-route: move-N -->` where N is the number of the repository the issue should move to, or\n"+
			"- `<!-- loop-route: keep -->` to leave the issue in this repository.\n",
		issue.Number, issue.Title, strings.TrimSpace(issue.Body))
	return sb.String()
}

// buildRepoMovePrompt renders the confirmation comment posted to the issue
// author. It begins with agentloopCommentPrefix so the resume scan never treats
// it as a reply.
func buildRepoMovePrompt(author string, target routingCandidate, reason string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb,
		"%s @%s — this issue looks like it belongs in the `%s` repository (%s) rather than here.",
		agentloopCommentPrefix, author, target.Name, target.RepoURL)
	if reason != "" {
		fmt.Fprintf(&sb, "\n\n> %s", reason)
	}
	sb.WriteString("\n\nReply `yes` to move it there, or `no` to keep it here.")
	return sb.String()
}
