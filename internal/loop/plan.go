package loop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/clone"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/tracker"
)

// planBranchName is the dedicated branch agentloop pushes the plan to for
// issue n. It is unique per issue and distinct from the agent's "issue-N-<slug>"
// branches the code prompt uses, so a plan PR and a code PR can coexist on
// the same issue without their PR-feedback lookups colliding.
func planBranchName(n int) string {
	return fmt.Sprintf("plan-issue-%d", n)
}

// planFilePath is the plan-content file at the root of the plan PR. It is
// the only file the plan branch ever touches, so a reviewer's "Files changed"
// view of the plan PR shows exactly the plan markdown.
func planFilePath(n int) string {
	return fmt.Sprintf("ISSUE-%d.md", n)
}

// planPRTitle is the plan PR's title; format matches the per-issue convention
// established by the code prompt.
func planPRTitle(issue forges.Issue) string {
	return fmt.Sprintf("Plan: #%d %s", issue.Number, issue.Title)
}

// planPRBody is the plan PR's body. It is intentionally short — the plan
// itself lives in the file the PR adds — and reminds the reader that the
// PR is review-only.
func planPRBody(issue forges.Issue) string {
	return fmt.Sprintf(
		"Plan for #%d.\n\n"+
			"This PR exists only to host the plan for review. Leave feedback either as a "+
			"comment on the issue, or as an inline comment on the **Files changed** tab "+
			"here — agentloop forwards both surfaces to the planning agent on the next "+
			"tick. Do not merge this PR — the %q label marks it as review-only.",
		issue.Number, PlanPRLabel)
}

// writePlanCommit commits content to file path on the dedicated plan branch
// in dir, then force-pushes the branch to origin. The clone is recycled
// from a previous agent run (cleanup hasn't fired yet), so the working tree
// may have arbitrary state — we reset to the base branch's tip before
// staging the plan file so the commit is reproducible.
//
// The commit uses an agentloop bot identity so the operation works even when
// the surrounding environment has no global git user configured (tests, fresh
// containers).
func writePlanCommit(ctx context.Context, dir, branch, baseBranch, path, content, message, helperCmd string) error {
	steps := [][]string{
		clone.CredArgs(helperCmd, "fetch", "--prune", "origin"),
		{"checkout", "-B", branch, "origin/" + baseBranch},
	}
	for _, args := range steps {
		if err := gitCmd(ctx, dir, args...); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(dir, path), []byte(content), 0o644); err != nil {
		return fmt.Errorf("write plan file: %w", err)
	}
	steps = [][]string{
		{"add", "--", path},
		{
			"-c", "user.email=agentloop@invalid",
			"-c", "user.name=agentloop",
			// --no-verify skips the target project's pre-commit hooks.
			// The clone has the project's hooks installed (ActivatePreCommit)
			// so the *agent's* code commits run the same checks a developer
			// sees. This plan commit only writes the review-only ISSUE-N.md
			// artifact, which has nothing to do with the project's code
			// quality — running its hooks (e.g. a Dagger-based lint that can't
			// start its engine in the pod) would wrongly block the plan flow.
			"commit", "--no-verify", "--allow-empty", "-m", message,
		},
		clone.CredArgs(helperCmd, "push", "--force", "origin", branch),
	}
	for _, args := range steps {
		if err := gitCmd(ctx, dir, args...); err != nil {
			return err
		}
	}
	return nil
}

// gitCmd invokes git in dir with args. The output is captured and surfaced
// on failure so a "fatal: ..." line is visible in the error message.
func gitCmd(ctx context.Context, dir string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %s: %w\n%s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// publishPlanPR is the plan-prompt path for postResult: it writes the plan
// markdown to a dedicated branch, opens (or updates) a do-not-merge PR for
// review, persists the PR's coordinates in meta and updates the issue body
// with a link to the diff view where the user can leave inline comments.
//
// Idempotent: a re-trigger of the plan prompt updates the same PR rather
// than opening a duplicate.
func (r *Runner) publishPlanPR(ctx context.Context, p *config.Prompt, issue forges.Issue, text string) error {
	n := issue.Number
	branch := planBranchName(n)
	path := planFilePath(n)
	commitMsg := fmt.Sprintf("plan: refresh plan for issue #%d", n)

	if err := r.ensureClone(ctx, n); err != nil {
		return fmt.Errorf("ensure clone: %w", err)
	}

	if err := writePlanCommit(ctx, r.cloneDir(n), branch, r.Loop.Config.HeadBranch, path, ensureTrailingNewline(text), commitMsg, r.HelperCmd); err != nil {
		return fmt.Errorf("write plan commit: %w", err)
	}

	prNum, prURL, err := r.createOrUpdatePlanPR(ctx, issue, branch)
	if err != nil {
		return fmt.Errorf("create/update plan PR: %w", err)
	}

	st := r.store(n)
	if err := st.Set(planPRNumberKey, strconv.Itoa(prNum)); err != nil {
		return err
	}
	if err := st.Set(planPRURLKey, prURL); err != nil {
		return err
	}

	// Refresh the issue body so concurrent edits between this tick's start and
	// now are not clobbered.
	fresh, err := r.Tracker.GetIssue(ctx, n)
	if err != nil {
		return fmt.Errorf("get issue for body update: %w", err)
	}
	link := fmt.Sprintf("[View and comment on the plan](%s/files)", prURL)
	body := prependManagedSection(fresh.Body, planSectionMarker(p.Name), link)
	return r.Tracker.UpdateIssueBody(ctx, n, body)
}

// createOrUpdatePlanPR opens a do-not-merge PR for branch when none exists
// yet, or updates the existing one's body in place. The body is intentionally
// rewritten on every call so it always reflects the current title and the
// up-to-date "do not merge" reminder.
func (r *Runner) createOrUpdatePlanPR(ctx context.Context, issue forges.Issue, branch string) (int, string, error) {
	body := planPRBody(issue)
	if existing, err := r.Tracker.FindPRByBranchPrefix(ctx, branch); err != nil {
		return 0, "", err
	} else if existing != nil {
		if err := r.Tracker.UpdatePRBody(ctx, existing.Number, body); err != nil {
			return 0, "", fmt.Errorf("update plan PR #%d body: %w", existing.Number, err)
		}
		return existing.Number, existing.HTMLURL, nil
	}
	num, htmlURL, err := r.Tracker.CreatePR(ctx, tracker.CreatePROpts{
		Head:   branch,
		Base:   r.Loop.Config.HeadBranch,
		Title:  planPRTitle(issue),
		Body:   body,
		Labels: []string{PlanPRLabel},
	})
	if err != nil {
		return 0, "", err
	}
	return num, htmlURL, nil
}

// ensureTrailingNewline guarantees the plan file ends with one newline so
// `git add` does not produce a "no newline at end of file" diff marker.
func ensureTrailingNewline(s string) string {
	if s == "" {
		return ""
	}
	if strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}

// prependManagedSection rewrites the section delimited by
// "<!-- <marker> -->" / "<!-- /<marker> -->" to content. If the markers
// exist, the section is replaced in place (preserving its current
// position). If they are absent, the section is inserted at the TOP of
// body — used by the plan flow so the link to the plan PR is visible at
// the top of the issue.
func prependManagedSection(body, marker, content string) string {
	openTag := "<!-- " + marker + " -->"
	closeTag := "<!-- /" + marker + " -->"
	section := openTag + "\n" + content + "\n" + closeTag

	start := strings.Index(body, openTag)
	if start < 0 {
		return prependBody(body, section)
	}
	rel := strings.Index(body[start+len(openTag):], closeTag)
	if rel < 0 {
		return prependBody(body, section)
	}
	end := start + len(openTag) + rel + len(closeTag)
	return body[:start] + section + body[end:]
}

// prependBody inserts section above body, separated by a blank line. An
// empty body becomes just the section. Leading newlines in body are
// trimmed so the section always appears at line 0.
func prependBody(body, section string) string {
	body = strings.TrimLeft(body, "\n")
	if body == "" {
		return section + "\n"
	}
	return section + "\n\n" + body
}

// appendManagedSection rewrites the section delimited by
// "<!-- <marker> -->" / "<!-- /<marker> -->" to content. If the markers
// exist, the section is replaced in place (preserving its current
// position — so a user who moved the block elsewhere keeps it there). If
// they are absent, the section is appended at the BOTTOM of body — used by
// the waiting-on-dependencies flow so the note appears below the issue's
// own description, matching the convention shown in #248.
func appendManagedSection(body, marker, content string) string {
	openTag := "<!-- " + marker + " -->"
	closeTag := "<!-- /" + marker + " -->"
	section := openTag + "\n" + content + "\n" + closeTag

	start := strings.Index(body, openTag)
	if start < 0 {
		return appendBody(body, section)
	}
	rel := strings.Index(body[start+len(openTag):], closeTag)
	if rel < 0 {
		return appendBody(body, section)
	}
	end := start + len(openTag) + rel + len(closeTag)
	return body[:start] + section + body[end:]
}

// appendBody inserts section below body, separated by a blank line. An
// empty body becomes just the section. Trailing newlines in body are
// trimmed so the section always sits flush against the issue text.
func appendBody(body, section string) string {
	body = strings.TrimRight(body, "\n")
	if body == "" {
		return section + "\n"
	}
	return body + "\n\n" + section + "\n"
}

// stripManagedSection removes the "<!-- <marker> -->" / "<!-- /<marker> -->"
// block from body if present, along with the blank line that separated it
// from the surrounding text. Returns body unchanged when the markers are
// absent (or malformed — open tag without close tag).
func stripManagedSection(body, marker string) string {
	openTag := "<!-- " + marker + " -->"
	closeTag := "<!-- /" + marker + " -->"

	start := strings.Index(body, openTag)
	if start < 0 {
		return body
	}
	rel := strings.Index(body[start+len(openTag):], closeTag)
	if rel < 0 {
		return body
	}
	end := start + len(openTag) + rel + len(closeTag)
	// Eat one immediately-following newline so a section originally
	// inserted with a trailing "\n" does not leave a blank line behind.
	if end < len(body) && body[end] == '\n' {
		end++
	}
	// If the block started after a blank-line separator, eat the leading
	// "\n\n" that appendBody/prependBody inserted to space it from the
	// surrounding text, so removing the block leaves the body tidy.
	trimStart := start
	for trimStart > 0 && body[trimStart-1] == '\n' {
		trimStart--
	}
	// Preserve at most one trailing newline of whatever came before, so
	// the issue body keeps its usual paragraph break.
	if trimStart < start {
		trimStart++
	}
	return body[:trimStart] + body[end:]
}

// readPlanPR returns the plan PR number and URL persisted in meta, or (0,
// "", false) when no plan PR has been opened yet for this issue.
func readPlanPR(st storeGetter) (int, string, bool) {
	numStr, ok, _ := st.Get(planPRNumberKey)
	if !ok || numStr == "" {
		return 0, "", false
	}
	num, err := strconv.Atoi(strings.TrimSpace(numStr))
	if err != nil {
		return 0, "", false
	}
	url, _, _ := st.Get(planPRURLKey)
	return num, url, true
}

// recordCodePR persists the code PR's number and HTML URL into per-issue
// meta when they differ from what is already on disk. Best-effort: the
// keys exist so the Web UI can link to the PR (issue #135), so a write
// error is logged via the returned error but should not block the caller.
func recordCodePR(st codePRWriter, number int, url string) error {
	if number <= 0 {
		return nil
	}
	want := strconv.Itoa(number)
	if cur, ok, _ := st.Get(codePRNumberKey); !ok || cur != want {
		if err := st.Set(codePRNumberKey, want); err != nil {
			return err
		}
	}
	if url == "" {
		return nil
	}
	if cur, ok, _ := st.Get(codePRURLKey); !ok || cur != url {
		if err := st.Set(codePRURLKey, url); err != nil {
			return err
		}
	}
	return nil
}

// storeGetter is the read-only slice of meta.Store readPlanPR needs.
// Defined as an interface so tests can exercise readPlanPR without a
// full meta directory on disk.
type storeGetter interface {
	Get(key string) (string, bool, error)
}

// codePRWriter is the read/write slice of meta.Store recordCodePR needs.
type codePRWriter interface {
	storeGetter
	Set(key, value string) error
}

// planStageLabels is the set of labels that mean "this issue is still in the
// plan stage": the input, in-process and output labels of every prompt that
// emits a plan PR (UpdateIssueBody=true). An issue carrying none of these has
// either advanced past planning (e.g. to loop/code) or been quarantined to
// NeedSupervisor — either way the plan PR has served its purpose.
func (r *Runner) planStageLabels() map[string]bool {
	set := map[string]bool{}
	for _, p := range r.Loop.Prompts {
		if !p.UpdateIssueBody {
			continue
		}
		set[p.InputLabel] = true
		set[p.InProcessLabel] = true
		set[p.OutputLabel] = true
	}
	return set
}

// planPRClosedComment is the short note left on a plan PR when reconcilePlanPRs
// closes it. The wording matches the issue description in #246.
const planPRClosedComment = "agentloop: planning complete or issue closed — closing this plan PR."

// reconcilePlanPRs closes plan PRs that no longer need review. A plan PR is
// stale when its issue is closed (the plan is moot) or no longer carries any
// loop/plan* label (it has advanced past planning, typically to loop/code*).
// The plan PR itself is identified by carrying PlanPRLabel and by its
// "plan-issue-<N>" head branch.
//
// Idempotent: ListPRsByLabel only returns open PRs, so a previously-closed
// plan PR is naturally filtered out — a per-tick rescan neither re-closes nor
// re-comments. A do-not-merge PR with an unrecognised head branch (e.g. a
// human-applied label on an unrelated PR) is left untouched.
//
// Backlog reaping: the scan covers every open do-not-merge PR, not just those
// whose meta still references them, so plan PRs whose per-issue clone has
// already been torn down are reaped on subsequent ticks too.
func (r *Runner) reconcilePlanPRs(ctx context.Context) error {
	stage := r.planStageLabels()
	if len(stage) == 0 {
		return nil
	}
	prs, err := r.Tracker.ListPRsByLabel(ctx, PlanPRLabel)
	if err != nil {
		return fmt.Errorf("list plan PRs: %w", err)
	}
	var errs []error
	for _, pr := range prs {
		issueNum, ok := issueFromPlanBranch(pr.Head)
		if !ok {
			continue
		}
		if err := r.maybeClosePlanPR(ctx, pr, issueNum, stage); err != nil {
			errs = append(errs, fmt.Errorf("plan PR #%d: %w", pr.Number, err))
		}
	}
	return errors.Join(errs...)
}

// maybeClosePlanPR closes one plan PR if its issue has clearly left the plan
// stage (issue closed, issue deleted, or no plan-stage label remaining).
func (r *Runner) maybeClosePlanPR(ctx context.Context, pr tracker.PR, issueNum int, stage map[string]bool) error {
	issue, err := r.Tracker.GetIssue(ctx, issueNum)
	if errors.Is(err, forges.ErrNotFound) {
		// Issue was deleted — the plan PR has nothing to review anyway.
		return r.closePlanPR(ctx, pr)
	}
	if err != nil {
		return err
	}
	if issue.State != "closed" {
		for _, l := range labelNames(issue) {
			if stage[l] {
				return nil // still in planning
			}
		}
	}
	return r.closePlanPR(ctx, pr)
}

// closePlanPR leaves a short comment on the plan PR and then closes it. The
// comment is best-effort — a tracker that rejects it is logged via the error
// but does not block the close, so a flaky CreateComment cannot keep stale
// plan PRs open forever. The stats counter is bumped on a successful close.
func (r *Runner) closePlanPR(ctx context.Context, pr tracker.PR) error {
	if err := r.Tracker.CreateComment(ctx, pr.Number, planPRClosedComment); err != nil {
		return fmt.Errorf("comment: %w", err)
	}
	if err := r.Tracker.ClosePR(ctx, pr.Number); err != nil {
		return fmt.Errorf("close: %w", err)
	}
	r.stats.planPRsClosed++
	return nil
}

// issueFromPlanBranch parses the issue number out of a "plan-issue-<N>"
// branch name. Returns (0, false) for any other shape.
func issueFromPlanBranch(branch string) (int, bool) {
	const prefix = "plan-issue-"
	if !strings.HasPrefix(branch, prefix) {
		return 0, false
	}
	n, err := strconv.Atoi(branch[len(prefix):])
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}
