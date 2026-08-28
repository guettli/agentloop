package loop

// The repo-routing lane detects an issue that was filed in the wrong repo and,
// after the author confirms, transfers it to the matching repo (issue #1047).
//
// Like the mention-answer lane it is independent of the label state machine: it
// uses its own lock file (reporouting.lock) and its own per-issue meta keys, and
// it marks its verdict with plain (non-loop/) labels so a routed issue can still
// travel the loop/plan → loop/code workflow untouched.
//
// The candidate set is ALWAYS r.SiblingRepos — the other repositories this same
// AgentLoop instance manages. agentloop never proposes a repo it does not
// manage, even one its token can see. The feature is a no-op unless
// Config.RepoRouting is set AND at least one sibling repo is configured.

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

// RepoRef identifies one configured sibling repository as a routing target.
// Domain/Owner/Repo are the parsed forms of RepoURL (see forges.ParseRepoURL),
// carried so the transfer never has to re-parse.
type RepoRef struct {
	Name    string // the sibling loop's configured name
	RepoURL string
	Domain  string
	Owner   string
	Repo    string
}

const (
	// RepoRoutingCheckedLabel marks an issue the routing lane has already
	// evaluated so it is never re-checked. It lives OUTSIDE the loop/ namespace
	// (like RepoCheckReportLabel) so it rides alongside the loop/* state
	// machine without violating the single-loop-label invariant.
	RepoRoutingCheckedLabel     = "repo-routing-checked"
	repoRoutingCheckedLabelDesc = "agentloop checked whether this issue belongs in a different managed repo (issue #1047)."

	// RepoRoutingAwaitLabel marks an issue parked while agentloop waits for the
	// author to confirm (reply yes/no) a proposed move to another managed repo.
	RepoRoutingAwaitLabel     = "repo-routing-awaiting-move"
	repoRoutingAwaitLabelDesc = "agentloop proposed moving this issue to another managed repo and is waiting for the author to confirm (issue #1047)."

	// repoRoutingRunLockName is the lock file for an in-flight routing agent,
	// kept separate from agent.lock and answer.lock so the three lanes never
	// interfere.
	repoRoutingRunLockName = "reporouting.lock"

	// Per-issue meta keys for the routing lane.
	repoRoutingTargetKey     = "repo-routing-target"     // proposed target repo name, persisted at park time
	repoRoutingBaselineKey   = "repo-routing-baseline"   // max comment ID seen when the confirmation was posted
	repoRoutingAttemptsKey   = "repo-routing-attempts"   // dispatch retry counter for the check
	repoRoutingProvenanceKey = "repo-routing-provenance" // set once the pre-transfer provenance comment is posted
	pendingRepoRoutingKey    = "pending-repo-routing"    // JSON payload carried across the dispatched check run

	// repoRoutingMaxAttempts bounds how many times a routing check is retried
	// after a transient agent failure before the issue is marked checked and
	// left alone.
	repoRoutingMaxAttempts = 3

	// repoRoutingMaxPerTick bounds how many routing checks are dispatched in a
	// single tick so enabling the feature on a repo with a large open backlog
	// drains gradually instead of dispatching an agent per issue at once.
	repoRoutingMaxPerTick = 3
)

// pendingRepoRouting is the JSON payload written before a routing check is
// dispatched and consumed by finalizeRepoRouting: it records the run dir so the
// verdict is read from the routing run specifically, not whatever run happens
// to be newest (the label lane may have created one since).
type pendingRepoRouting struct {
	RunDir string `json:"runDir"`
}

// repoRoutingEnabled reports whether the routing lane should do any work: the
// per-repo toggle is on and there is at least one sibling repo to route to.
func (r *Runner) repoRoutingEnabled() bool {
	return r.Repo.Config.RepoRouting && len(r.SiblingRepos) > 0
}

// scanRepoRouting is the per-tick entry point, invoked from Runner.Run(). It is
// a no-op when the feature is disabled. Errors are collected rather than fatal
// so a forge hiccup on one issue cannot block the rest of the tick.
func (r *Runner) scanRepoRouting(ctx context.Context) error {
	if !r.repoRoutingEnabled() {
		return nil
	}
	var errs []error
	if err := r.finalizeRepoRouting(ctx); err != nil {
		errs = append(errs, fmt.Errorf("finalize repo routing: %w", err))
	}
	if err := r.resumeRepoMoves(ctx); err != nil {
		errs = append(errs, fmt.Errorf("resume repo moves: %w", err))
	}
	if err := r.detectRepoRouting(ctx); err != nil {
		errs = append(errs, fmt.Errorf("detect repo routing: %w", err))
	}
	return errors.Join(errs...)
}

// detectRepoRouting walks open issues and dispatches a routing check for those
// not yet evaluated, capped at repoRoutingMaxPerTick per tick.
func (r *Runner) detectRepoRouting(ctx context.Context) error {
	issues, err := r.Tracker.ListIssues(ctx, true)
	if err != nil {
		return fmt.Errorf("list issues: %w", err)
	}
	sortByPriority(issues, r.OpenedIssues)
	var errs []error
	dispatched := 0
	for _, issue := range issues {
		if dispatched >= repoRoutingMaxPerTick {
			break
		}
		if !r.routingCandidate(issue) {
			continue
		}
		started, err := r.dispatchRepoRouting(ctx, issue)
		if err != nil {
			errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
			continue
		}
		if started {
			dispatched++
		}
	}
	return errors.Join(errs...)
}

// routingCandidate reports whether issue is eligible for a routing check: open,
// authored by an allowlisted user, not escalated, and not already evaluated or
// parked awaiting confirmation.
func (r *Runner) routingCandidate(issue forges.Issue) bool {
	if hasLabel(issue, SupervisorLabel) {
		return false
	}
	if hasLabel(issue, RepoRoutingCheckedLabel) || hasLabel(issue, RepoRoutingAwaitLabel) {
		return false
	}
	return r.loginAllowed(issue.Author.Login)
}

// dispatchRepoRouting starts an agent whose sole job is to decide whether issue
// belongs in a different managed repo. It mirrors dispatchAnswer's scaffolding
// (clone gate, run dir, lock). The bool reports whether a run was actually
// started this tick (false when deferred behind a live lock or capped out).
func (r *Runner) dispatchRepoRouting(ctx context.Context, issue forges.Issue) (bool, error) {
	n := issue.Number
	// A live routing lock means the previous tick's agent has not finished yet.
	if _, live, err := r.isHeldLive(r.repoRoutingLockPath(n)); err != nil {
		return false, err
	} else if live {
		return false, nil
	}

	st := r.store(n)
	attempts, err := readIntKey(st, repoRoutingAttemptsKey)
	if err != nil {
		return false, err
	}
	if attempts >= repoRoutingMaxAttempts {
		// Give up quietly: mark checked so we never look at it again.
		return false, r.addRoutingLabel(ctx, issue, RepoRoutingCheckedLabel)
	}

	// A working clone gives the agent the current repo's context so it can
	// judge "does this belong HERE"; an empty SHA gates on the branch head only.
	if err := r.ensureCloneAtSHA(ctx, n, ""); err != nil {
		if isMirrorLag(err) {
			return false, nil // retry next tick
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
	body := buildRepoRoutingPrompt(r.Repo.Name, r.SiblingRepos)
	promptPath, err := writeRunPrompt(runDir, body, issue)
	if err != nil {
		return false, err
	}

	pm := pendingRepoRouting{RunDir: runDir}
	if enc, err := json.Marshal(pm); err == nil {
		if err := st.Set(pendingRepoRoutingKey, string(enc)); err != nil {
			return false, err
		}
	}

	info, err := r.dispatch(ctx, issueToAgent(issue), agent.StartSpec{
		Bin:         r.Bin,
		Config:      r.acpxFor(ctx, issue),
		CloneDir:    r.cloneDir(n),
		Session:     r.repoRoutingSessionName(n),
		PromptPath:  promptPath,
		OutputPath:  filepath.Join(runDir, agent.OutputFile),
		StderrPath:  filepath.Join(runDir, agent.StderrFile),
		TimeoutSecs: 0,
		// Share the answer lane's Kind so Adopt leaves this run alone — it is
		// not a label-lane run and must never overwrite agent.lock (issue #852).
		Kind: agent.KindAnswer,
	})
	if err != nil {
		return false, err
	}
	if err := lock.Write(r.repoRoutingLockPath(n), info); err != nil {
		return false, err
	}
	if err := setIntKey(st, repoRoutingAttemptsKey, attempts+1); err != nil {
		slog.ErrorContext(ctx, "bump repo-routing attempt counter failed",
			"component", "reporouting", "issue", n, "err", err)
	}
	return true, nil
}

// finalizeRepoRouting scans every per-issue meta dir for a completed routing
// run and either marks the issue checked (belongs here / no confident target)
// or posts a confirmation request and parks it.
func (r *Runner) finalizeRepoRouting(ctx context.Context) error {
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

// finalizeRepoRoutingRun inspects one issue's routing lock: if the owner has
// exited, read the run's verdict and act on it. Missing state is a no-op so the
// sweep can run every tick without a per-issue predicate.
func (r *Runner) finalizeRepoRoutingRun(ctx context.Context, n int) error {
	info, ok, err := lock.Read(r.repoRoutingLockPath(n))
	if err != nil {
		return err
	}
	if !ok {
		return nil // no routing run has ever been dispatched here
	}
	if r.live(info) {
		return nil // agent still running
	}

	st := r.store(n)
	defer func() {
		_ = lock.Release(r.repoRoutingLockPath(n))
		_ = st.Delete(pendingRepoRoutingKey)
		if info.Match != "" {
			if cerr := r.dispatcher().Cleanup(ctx, info); cerr != nil {
				slog.ErrorContext(ctx, "cleanup repo-routing worker failed",
					"component", "reporouting", "issue", n, "err", cerr)
			}
		}
	}()

	runDir := r.pendingRoutingRunDir(st)
	if runDir == "" {
		return nil // anomalous: retried next tick (bounded by the attempt cap)
	}
	res, err := agent.ReadResult(runDir)
	if err != nil || !res.Success || strings.TrimSpace(res.Text) == "" {
		return nil // transient failure: re-dispatched next tick until the cap
	}

	issue, err := r.Tracker.GetIssue(ctx, n)
	if err != nil {
		return err
	}
	target, ok := parseRouteVerdict(res.Text, r.SiblingRepos)
	if !ok {
		// Belongs here, or no confident match: mark checked and move on.
		return r.addRoutingLabel(ctx, issue, RepoRoutingCheckedLabel)
	}
	return r.proposeRepoMove(ctx, issue, target)
}

// proposeRepoMove posts a comment asking the author to confirm a move to target,
// records the proposal in meta, and parks the issue under RepoRoutingAwaitLabel.
func (r *Runner) proposeRepoMove(ctx context.Context, issue forges.Issue, target RepoRef) error {
	st := r.store(issue.Number)
	baseline, err := r.maxCommentID(ctx, issue.Number)
	if err != nil {
		return err
	}
	body := fmt.Sprintf(
		"%s @%s — this issue looks like it belongs in the **%s** repository (`%s`), "+
			"which this AgentLoop instance also manages. Reply `yes` to move it there, or `no` to keep it here.",
		agentloopCommentPrefix, issue.Author.Login, target.Name, target.RepoURL)
	if err := r.Tracker.CreateComment(ctx, issue.Number, body); err != nil {
		return err
	}
	if err := st.Set(repoRoutingTargetKey, target.Name); err != nil {
		return err
	}
	if err := setIntKey64(st, repoRoutingBaselineKey, baseline); err != nil {
		return err
	}
	return r.addRoutingLabel(ctx, issue, RepoRoutingAwaitLabel)
}

// resumeRepoMoves walks issues parked awaiting confirmation and acts on the
// author's reply: move on yes, drop the proposal on no.
func (r *Runner) resumeRepoMoves(ctx context.Context) error {
	issues, err := r.Tracker.ListIssuesByLabel(ctx, RepoRoutingAwaitLabel, true)
	if err != nil {
		return fmt.Errorf("list awaiting-move issues: %w", err)
	}
	var errs []error
	for _, issue := range issues {
		if err := r.resumeOneRepoMove(ctx, issue); err != nil {
			errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
		}
	}
	return errors.Join(errs...)
}

// resumeOneRepoMove reads new replies on a parked issue and drives the move or
// the decline. Ambiguous chatter advances the baseline and keeps waiting.
func (r *Runner) resumeOneRepoMove(ctx context.Context, issue forges.Issue) error {
	n := issue.Number
	st := r.store(n)
	targetName, ok, err := st.Get(repoRoutingTargetKey)
	if err != nil {
		return err
	}
	if !ok || targetName == "" {
		// Corrupt/absent proposal: unpark and mark checked.
		return r.settleRoutingProposal(ctx, issue)
	}
	target, found := r.siblingByName(targetName)
	if !found {
		// The target repo left the managed set since we proposed it.
		note := agentloopCommentPrefix + " The proposed target repository is no longer managed by this AgentLoop instance; leaving this issue where it is."
		_ = r.Tracker.CreateComment(ctx, n, note)
		return r.settleRoutingProposal(ctx, issue)
	}

	baseline, err := readInt64Key(st, repoRoutingBaselineKey)
	if err != nil {
		return err
	}
	comments, err := r.Tracker.ListIssueComments(ctx, n)
	if err != nil {
		return err
	}
	confirm, decline, maxID := scanConfirmationReplies(comments, baseline, r.allowedReplier)
	switch {
	case confirm:
		return r.performRepoMove(ctx, issue, target)
	case decline:
		note := fmt.Sprintf("%s Understood — keeping this issue in %s.", agentloopCommentPrefix, r.Repo.Name)
		if err := r.Tracker.CreateComment(ctx, n, note); err != nil {
			return err
		}
		return r.settleRoutingProposal(ctx, issue)
	default:
		// No clear yes/no yet: advance the baseline past any chatter so a later
		// explicit reply still has a higher ID, and keep waiting.
		if maxID > baseline {
			return setIntKey64(st, repoRoutingBaselineKey, maxID)
		}
		return nil
	}
}

// performRepoMove transfers issue to target after the author confirmed. On a
// cross-owner/cross-host proposal, or a forge without transfer, it tells the
// author a manual move is needed and settles the proposal instead.
func (r *Runner) performRepoMove(ctx context.Context, issue forges.Issue, target RepoRef) error {
	n := issue.Number
	srcDomain, srcOwner, _, err := forges.ParseRepoURL(r.Repo.Config.RepoURL)
	if err != nil {
		return fmt.Errorf("parse source repoURL: %w", err)
	}
	if !strings.EqualFold(srcDomain, target.Domain) || !strings.EqualFold(srcOwner, target.Owner) {
		return r.manualMoveFallback(ctx, issue, target,
			"a move is only automatic between repositories under the same owner on the same host")
	}

	// Post a one-time provenance note before the transfer so it travels with the
	// issue to its new home (GitHub preserves comments across a transfer).
	if err := r.postRoutingProvenance(ctx, issue, target); err != nil {
		return err
	}

	newURL, err := r.Tracker.TransferIssue(ctx, n, tracker.TransferTarget{
		Domain: target.Domain,
		Owner:  target.Owner,
		Repo:   target.Repo,
	})
	if err != nil {
		if errors.Is(err, tracker.ErrTransferUnsupported) {
			return r.manualMoveFallback(ctx, issue, target,
				"this forge has no automatic issue-transfer support")
		}
		return fmt.Errorf("transfer issue: %w", err)
	}
	slog.InfoContext(ctx, "repo-routing: transferred issue",
		"component", "reporouting", "loop", r.Repo.Name, "issue", n, "target", target.Name, "new_url", newURL)
	// The issue now lives in the target repo (where that repo's own loop will
	// process it); it is gone from here, so there is nothing left to relabel —
	// just drop the local proposal state.
	return r.clearRoutingMeta(r.store(n))
}

// manualMoveFallback tells the author the move must be done by hand and settles
// the proposal so agentloop does not keep asking.
func (r *Runner) manualMoveFallback(ctx context.Context, issue forges.Issue, target RepoRef, reason string) error {
	body := fmt.Sprintf(
		"%s I cannot move this issue automatically: %s. Please move it to %s (`%s`) by hand.",
		agentloopCommentPrefix, reason, target.Name, target.RepoURL)
	if err := r.Tracker.CreateComment(ctx, issue.Number, body); err != nil {
		return err
	}
	return r.settleRoutingProposal(ctx, issue)
}

// postRoutingProvenance posts the "moving this issue" note exactly once,
// guarded by a meta marker so a transient transfer retry does not double-post.
func (r *Runner) postRoutingProvenance(ctx context.Context, issue forges.Issue, target RepoRef) error {
	st := r.store(issue.Number)
	if _, ok, err := st.Get(repoRoutingProvenanceKey); err != nil {
		return err
	} else if ok {
		return nil
	}
	body := fmt.Sprintf("%s Moving this issue to %s (`%s`) as confirmed by @%s.",
		agentloopCommentPrefix, target.Name, target.RepoURL, issue.Author.Login)
	if err := r.Tracker.CreateComment(ctx, issue.Number, body); err != nil {
		return err
	}
	return st.Set(repoRoutingProvenanceKey, "1")
}

// settleRoutingProposal unparks a proposal that will not result in a transfer:
// it clears the await label, marks the issue checked, and drops proposal meta.
func (r *Runner) settleRoutingProposal(ctx context.Context, issue forges.Issue) error {
	if err := r.replaceRoutingLabel(ctx, issue, RepoRoutingAwaitLabel, RepoRoutingCheckedLabel); err != nil {
		return err
	}
	return r.clearRoutingMeta(r.store(issue.Number))
}

func (r *Runner) clearRoutingMeta(st *meta.Store) error {
	for _, k := range []string{repoRoutingTargetKey, repoRoutingBaselineKey, repoRoutingProvenanceKey} {
		if err := st.Delete(k); err != nil {
			return err
		}
	}
	return nil
}

// allowedReplier reports whether login may confirm/decline a proposed move. We
// accept any allowlisted user (the same trust boundary the rest of the loop
// uses), which includes the issue author.
func (r *Runner) allowedReplier(login string) bool {
	return r.loginAllowed(login)
}

// siblingByName returns the configured sibling with the given name.
func (r *Runner) siblingByName(name string) (RepoRef, bool) {
	for _, s := range r.SiblingRepos {
		if s.Name == name {
			return s, true
		}
	}
	return RepoRef{}, false
}

// --- label helpers (routing markers are plain, non-loop/ labels) ---

// addRoutingLabel ensures label exists and adds it to issue, preserving every
// other label the issue carries. A no-op when the issue already has it.
func (r *Runner) addRoutingLabel(ctx context.Context, issue forges.Issue, label string) error {
	if hasLabel(issue, label) {
		return nil
	}
	if err := r.Tracker.EnsureLabel(ctx, label, routingLabelDesc(label)); err != nil {
		return err
	}
	return r.Tracker.SetLabels(ctx, issue.Number, append(labelNames(issue), label))
}

// replaceRoutingLabel swaps remove for add on issue in a single SetLabels call,
// preserving every other label.
func (r *Runner) replaceRoutingLabel(ctx context.Context, issue forges.Issue, remove, add string) error {
	if err := r.Tracker.EnsureLabel(ctx, add, routingLabelDesc(add)); err != nil {
		return err
	}
	var out []string
	seen := false
	for _, l := range labelNames(issue) {
		if l == remove {
			continue
		}
		if l == add {
			seen = true
		}
		out = append(out, l)
	}
	if !seen {
		out = append(out, add)
	}
	return r.Tracker.SetLabels(ctx, issue.Number, out)
}

func routingLabelDesc(label string) string {
	switch label {
	case RepoRoutingCheckedLabel:
		return repoRoutingCheckedLabelDesc
	case RepoRoutingAwaitLabel:
		return repoRoutingAwaitLabelDesc
	default:
		return ""
	}
}

// --- run/meta helpers ---

func (r *Runner) repoRoutingLockPath(n int) string {
	return filepath.Join(r.metaDir(n), repoRoutingRunLockName)
}

func (r *Runner) repoRoutingSessionName(n int) string {
	return fmt.Sprintf("agentloop-%s-issue-%d-routing", r.Repo.Name, n)
}

// pendingRoutingRunDir returns the run dir recorded for the dispatched check, or
// "" when the payload is missing/corrupt.
func (r *Runner) pendingRoutingRunDir(st *meta.Store) string {
	v, ok, err := st.Get(pendingRepoRoutingKey)
	if err != nil || !ok {
		return ""
	}
	var pm pendingRepoRouting
	if json.Unmarshal([]byte(v), &pm) != nil {
		return ""
	}
	return pm.RunDir
}

// maxCommentID returns the highest comment ID currently on issue n (0 when the
// issue has no comments). Used as the reply baseline for a proposed move.
func (r *Runner) maxCommentID(ctx context.Context, n int) (int64, error) {
	comments, err := r.Tracker.ListIssueComments(ctx, n)
	if err != nil {
		return 0, err
	}
	var maxID int64
	for _, c := range comments {
		if c.ID > maxID {
			maxID = c.ID
		}
	}
	return maxID, nil
}

// --- pure helpers (unit-tested directly) ---

// buildRepoRoutingPrompt renders the instructions the routing agent runs with.
// The agent is given the current repo and the candidate sibling repos and must
// end its reply with a single "ROUTE: <name>" line naming one candidate or
// "none". It never edits the issue or pushes commits.
func buildRepoRoutingPrompt(currentRepo string, candidates []RepoRef) string {
	var sb strings.Builder
	fmt.Fprintf(&sb,
		"You are triaging where an issue belongs. It was filed in the **%s** repository, "+
			"whose source is available in your working directory. Read the issue below and "+
			"decide whether it actually belongs in one of the OTHER repositories this AgentLoop "+
			"instance manages, listed here:\n\n", currentRepo)
	for _, c := range candidates {
		fmt.Fprintf(&sb, "- %s (%s)\n", c.Name, c.RepoURL)
	}
	sb.WriteString("\nRules:\n")
	sb.WriteString("- Only consider the repositories listed above. Never propose any other repository.\n")
	fmt.Fprintf(&sb, "- If the issue fits the current repository (%s) as well as or better than any listed one, keep it here.\n", currentRepo)
	sb.WriteString("- Do NOT push commits, do NOT edit the issue, do NOT change labels.\n")
	sb.WriteString("- End your reply with a single line `ROUTE: <name>` where `<name>` is exactly one of the repository names listed above, or `none` to keep the issue where it is.\n")
	sb.WriteString("- Briefly justify your choice on the lines before the ROUTE line.\n")
	return sb.String()
}

// parseRouteVerdict extracts the routing decision from the agent's final
// message. It reads the LAST `ROUTE:` line and matches its value (case
// insensitively) against a candidate name. A value of "none"/"here"/empty, or a
// value that names no listed candidate, yields ok=false — this is what enforces
// "only ever route to a configured repo".
func parseRouteVerdict(text string, candidates []RepoRef) (RepoRef, bool) {
	var value string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		rest, ok := cutRoutePrefix(line)
		if !ok {
			continue
		}
		value = strings.TrimSpace(rest)
	}
	value = strings.Trim(value, "`*_\"' .")
	if value == "" || strings.EqualFold(value, "none") || strings.EqualFold(value, "here") {
		return RepoRef{}, false
	}
	for _, c := range candidates {
		if strings.EqualFold(c.Name, value) {
			return c, true
		}
	}
	return RepoRef{}, false
}

// cutRoutePrefix strips a leading "ROUTE:" marker (case-insensitive, tolerating
// surrounding markdown like "**ROUTE:**") and returns the remainder.
func cutRoutePrefix(line string) (string, bool) {
	trimmed := strings.TrimLeft(line, "*_> `")
	upper := strings.ToUpper(trimmed)
	if !strings.HasPrefix(upper, "ROUTE:") {
		return "", false
	}
	return trimmed[len("ROUTE:"):], true
}

// scanConfirmationReplies reads comments newer than baseline authored by an
// allowed replier and returns whether a clear confirmation or decline was
// found (oldest qualifying reply wins), plus the max comment ID scanned.
func scanConfirmationReplies(comments []forges.Comment, baseline int64, allowed func(string) bool) (confirm, decline bool, maxID int64) {
	maxID = baseline
	var chosen *forges.Comment
	for i := range comments {
		c := comments[i]
		if c.ID > maxID {
			maxID = c.ID
		}
		if c.ID <= baseline {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(c.Body), agentloopCommentPrefix) {
			continue // never treat agentloop's own posts as a reply
		}
		if !allowed(c.Author.Login) {
			continue
		}
		yes, no := parseConfirmation(c.Body)
		if !yes && !no {
			continue
		}
		if chosen == nil || c.ID < chosen.ID {
			cc := c
			chosen = &cc
		}
	}
	if chosen != nil {
		confirm, decline = parseConfirmation(chosen.Body)
	}
	return confirm, decline, maxID
}

// parseConfirmation classifies a reply body as a yes, a no, or neither. It
// inspects the first non-empty line's leading word so a terse "yes"/"no" (the
// documented reply) is recognised while longer prose stays ambiguous.
func parseConfirmation(body string) (confirm, decline bool) {
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		word := strings.ToLower(strings.Trim(firstWord(line), "`*_\"'.,!"))
		switch word {
		case "yes", "y", "yep", "yeah", "confirm", "confirmed", "ok", "okay", "move", "sure":
			return true, false
		case "no", "n", "nope", "keep", "cancel", "stay":
			return false, true
		}
		return false, false // first meaningful line was neither
	}
	return false, false
}

func firstWord(s string) string {
	if i := strings.IndexAny(s, " \t"); i >= 0 {
		return s[:i]
	}
	return s
}

// readIntKey / setIntKey / readInt64Key / setIntKey64 are small typed accessors
// over meta.Store for the routing lane's numeric keys.
func readIntKey(st *meta.Store, key string) (int, error) {
	v, ok, err := st.Get(key)
	if err != nil || !ok || strings.TrimSpace(v) == "" {
		return 0, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return 0, nil
	}
	return n, nil
}

func setIntKey(st *meta.Store, key string, n int) error {
	return st.Set(key, strconv.Itoa(n))
}

func readInt64Key(st *meta.Store, key string) (int64, error) {
	v, ok, err := st.Get(key)
	if err != nil || !ok || strings.TrimSpace(v) == "" {
		return 0, err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return 0, nil
	}
	return n, nil
}

func setIntKey64(st *meta.Store, key string, n int64) error {
	return st.Set(key, strconv.FormatInt(n, 10))
}
