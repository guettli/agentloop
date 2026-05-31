// Package loop runs one loops/REPO-NAME directory: it drives the issue label
// state machine described in README "Loop" using the tracker, per-issue meta
// stores, locks, clones and the acpx agent runner.
package loop

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/clone"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/gitcred"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/tracker"
)

// SupervisorLabel is added to an issue that needs human attention. It is always
// treated as a global exclusion label.
const SupervisorLabel = config.SupervisorLabel

const (
	lockFile          = "agent.lock"
	metaSuffix        = ".meta"
	defaultCrashWatch = 5 * time.Second
	defaultCrashPoll  = 100 * time.Millisecond

	// cleanupKeepRuns is how many of the most recent run directories to keep
	// after a terminal transition, regardless of age (post-mortem history).
	cleanupKeepRuns = 5
	// cleanupRunMargin is added to meta.RateLimitWindow when pruning run dirs so
	// the rate-limiter, which counts starts within RateLimitWindow, keeps seeing
	// every relevant run after a prune.
	cleanupRunMargin = 10 * time.Minute
)

// Runner processes one loop.
type Runner struct {
	Loop    *config.Loop
	Acpx    *agent.Config
	Tracker tracker.Tracker

	// IssuesDir is loops/REPO-NAME/issues.
	IssuesDir string

	// Now is the clock; defaults to time.Now.
	Now func() time.Time

	// BootTime returns the host's last-boot wallclock time. Defaults to
	// lock.BootTime (reads /proc/stat). It is used to classify a stale per-issue
	// lock as either "interrupted by a reboot" (lock written before boot — the
	// issue is re-queued) or "agent crashed" (lock written after boot — current
	// NeedSupervisor behaviour). Tests inject a fake to stay hermetic.
	BootTime func() (time.Time, error)

	// Bin overrides the acpx binary (tests). Empty means "acpx".
	Bin string

	// HelperCmd is the git credential.helper installed into each clone so the
	// agent can push (see internal/gitcred). It is typically
	// "!'<abs agentloop path>' git-credential". Empty disables installation
	// (tests use file:// origins that need no credentials).
	HelperCmd string

	// CrashWatch is how long startOne watches a freshly started agent for an
	// early crash; defaults to 5s. CrashPoll is the poll interval.
	CrashWatch time.Duration
	CrashPoll  time.Duration
}

// Run executes the loop once: ensure labels exist, then for each prompt finish
// completed agents and start new ones.
//
// Errors are collected rather than fatal: one failing prompt (or one failing
// issue within a prompt) must not prevent the others from being processed,
// otherwise a single unresolvable error would block the whole loop forever. All
// collected errors are joined and returned, so the caller still learns that
// something failed (and the overall command exits non-zero).
func (r *Runner) Run(ctx context.Context) error {
	// A failure to ensure labels is still fatal for this loop: the label state
	// machine cannot run without them.
	if err := r.ensureLabels(ctx); err != nil {
		return fmt.Errorf("ensure labels: %w", err)
	}
	var errs []error
	// Enforce loop/* label uniqueness before any prompt-level work. An issue
	// carrying more than one loop/* label is ambiguous (trackers have no
	// mutually-exclusive label groups), so quarantine it to NeedSupervisor.
	// Running this first means a quarantined issue has already lost its loop/*
	// labels by the time finish/start query the tracker, so it cannot be acted
	// on twice in the same tick.
	if err := r.quarantineMultiLoop(ctx); err != nil {
		errs = append(errs, fmt.Errorf("quarantine multi-loop: %w", err))
	}
	// Flag orphan agents (a live lock whose issue no longer carries the matching
	// ProcessingLabel) before finish/start, so the per-prompt concurrency count
	// derived from ProcessingLabel is trustworthy in this same tick.
	if err := r.reconcile(ctx); err != nil {
		errs = append(errs, fmt.Errorf("reconcile: %w", err))
	}
	for _, p := range r.Loop.Prompts {
		if err := r.finish(ctx, p); err != nil {
			errs = append(errs, fmt.Errorf("prompt %s finish: %w", p.Name, err))
		}
		if err := r.start(ctx, p); err != nil {
			errs = append(errs, fmt.Errorf("prompt %s start: %w", p.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (r *Runner) ensureLabels(ctx context.Context) error {
	if err := r.Tracker.EnsureLabel(ctx, SupervisorLabel); err != nil {
		return err
	}
	for _, p := range r.Loop.Prompts {
		for _, l := range []string{p.InputLabel, p.ProcessingLabel, p.OutputLabel} {
			if err := r.Tracker.EnsureLabel(ctx, l); err != nil {
				return err
			}
		}
	}
	return nil
}

// quarantineMultiLoop moves any issue carrying more than one loop/* label to
// NeedSupervisor. It only sees labels this loop manages (the union of every
// prompt's input/processing/output labels), which is the same scope finish/start
// operate on.
func (r *Runner) quarantineMultiLoop(ctx context.Context) error {
	managed := r.managedLabels()
	seen := map[int]bool{}
	var errs []error
	for _, l := range managed {
		issues, err := r.Tracker.ListIssuesByLabel(ctx, l, false)
		if err != nil {
			errs = append(errs, fmt.Errorf("list %q: %w", l, err))
			continue
		}
		for _, issue := range issues {
			if seen[issue.Number] {
				continue
			}
			seen[issue.Number] = true
			if len(loopLabels(issue)) <= 1 {
				continue
			}
			if err := r.quarantineOne(ctx, issue); err != nil {
				errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
			}
		}
	}
	return errors.Join(errs...)
}

// quarantineOne moves a single multi-labelled issue to NeedSupervisor, mirroring
// fail but with a duplicate-label explanation.
func (r *Runner) quarantineOne(ctx context.Context, issue forges.Issue) error {
	note := fmt.Sprintf(
		"agentloop: issue carries multiple loop/* labels (%s). "+
			"Resolve by leaving exactly one (or none) before removing %s.",
		strings.Join(loopLabels(issue), ", "), SupervisorLabel)
	return r.fail(ctx, issue, note)
}

// managedLabels is the sorted, deduped union of every prompt's input,
// processing and output labels.
func (r *Runner) managedLabels() []string {
	set := map[string]bool{}
	for _, p := range r.Loop.Prompts {
		for _, l := range []string{p.InputLabel, p.ProcessingLabel, p.OutputLabel} {
			set[l] = true
		}
	}
	out := make([]string, 0, len(set))
	for l := range set {
		out = append(out, l)
	}
	sort.Strings(out)
	return out
}

// reconcile flags orphan agents: a per-issue lock whose owner process is alive
// but whose issue no longer carries the matching ProcessingLabel (the label was
// removed or swapped externally). Such an agent runs untracked, leaks its lock
// and is uncounted by concurrency, so the README treats it as tampered state
// and moves the issue to NeedSupervisor (best-effort killing the agent).
func (r *Runner) reconcile(ctx context.Context) error {
	locks, err := r.listLiveLocks()
	if err != nil {
		return err
	}
	byName := map[string]*config.Prompt{}
	for _, p := range r.Loop.Prompts {
		byName[p.Name] = p
	}
	var errs []error
	for _, lk := range locks {
		if err := r.reconcileOne(ctx, lk, byName); err != nil {
			errs = append(errs, fmt.Errorf("issue %d: %w", lk.number, err))
		}
	}
	return errors.Join(errs...)
}

func (r *Runner) reconcileOne(ctx context.Context, lk liveLock, byName map[string]*config.Prompt) error {
	issue, err := r.Tracker.GetIssue(ctx, lk.number)
	if errors.Is(err, forges.ErrNotFound) {
		// The issue was deleted out from under a running agent: clean up the
		// orphan, but there is no issue left to label or comment on.
		r.dropOrphan(lk)
		return nil
	}
	if err != nil {
		return err
	}
	if r.lockMatchesLabels(lk, issue) {
		return nil // healthy: the expected ProcessingLabel is still present
	}
	// Orphan: kill the agent best-effort, then route the issue to NeedSupervisor
	// (fail releases the lock, posts the note and clears the prompt meta).
	r.killOrphan(lk.info)
	note := "agentloop: orphan agent detected — the processing label was removed " +
		"externally while the agent was still running, so its state was tampered with."
	return r.fail(ctx, issue, note)
}

// lockMatchesLabels reports whether issue still carries the ProcessingLabel that
// the lock's prompt expects. For a lock written before the prompt name was
// persisted (pre-upgrade) or whose prompt is no longer configured, it falls
// back to "carries any of this loop's ProcessingLabels", so in-flight agents
// started before an upgrade are not spuriously flagged.
func (r *Runner) lockMatchesLabels(lk liveLock, issue forges.Issue) bool {
	if p, ok := r.promptByName(lk.prompt); ok {
		return hasLabel(issue, p.ProcessingLabel)
	}
	for _, p := range r.Loop.Prompts {
		if hasLabel(issue, p.ProcessingLabel) {
			return true
		}
	}
	return false
}

func (r *Runner) promptByName(name string) (*config.Prompt, bool) {
	if name == "" {
		return nil, false
	}
	for _, p := range r.Loop.Prompts {
		if p.Name == name {
			return p, true
		}
	}
	return nil, false
}

// killOrphan sends SIGTERM to a still-live orphan agent. Failures are logged,
// not fatal: the reconcile must proceed to flag the issue regardless.
func (r *Runner) killOrphan(info lock.Info) {
	if !lock.Live(info) {
		return
	}
	if err := syscall.Kill(info.PID, syscall.SIGTERM); err != nil {
		log.Printf("orphan agent pid %d: SIGTERM: %v", info.PID, err)
	}
}

// dropOrphan cleans up after an orphan whose issue no longer exists: kill the
// agent, release the lock and clear the prompt meta. There is no issue to label.
func (r *Runner) dropOrphan(lk liveLock) {
	r.killOrphan(lk.info)
	_ = lock.Release(r.lockPath(lk.number))
	_ = r.store(lk.number).Delete(promptKey)
}

// finish handles issues in the prompt's ProcessingLabel whose agent has exited
// (per-issue lock stale). It is the reconcile + for-each-2 step combined: a
// crashed agent leaves a stale lock and is treated here.
func (r *Runner) finish(ctx context.Context, p *config.Prompt) error {
	issues, err := r.Tracker.ListIssuesByLabel(ctx, p.ProcessingLabel, false)
	if err != nil {
		return err
	}
	// Process every issue; collect per-issue errors so one stuck issue does not
	// block the rest.
	var errs []error
	for _, issue := range issues {
		_, live, err := lock.IsHeldLive(r.lockPath(issue.Number))
		if err != nil {
			errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
			continue
		}
		if live {
			continue // agent still running
		}
		if err := r.finishOne(ctx, p, issue); err != nil {
			errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
		}
	}
	return errors.Join(errs...)
}

func (r *Runner) finishOne(ctx context.Context, p *config.Prompt, issue forges.Issue) error {
	runDir, runOK, err := r.store(issue.Number).LatestRunDir()
	if err != nil {
		return err
	}
	var (
		res     agent.Result
		readErr error
	)
	if runOK {
		res, readErr = agent.ReadResult(runDir)
	}
	// If the run never finished (no run dir, output unreadable, or no terminal
	// frame in the stream) AND the per-issue lock was written before the current
	// boot, classify this as a host reboot rather than an agent crash and
	// re-queue the issue for a fresh start on the next tick. A reboot leaves
	// every lockfile in place but truncates output mid-stream, so the two
	// signals together uniquely identify it. A run that recorded an explicit
	// error or stopReason falls through to the existing fail path: the agent
	// reported a real outcome before the reboot, which is not something to
	// silently retry.
	if rebootInterruption(runOK, res, readErr) {
		rebooted, err := r.lockWrittenBeforeBoot(issue.Number)
		if err != nil {
			log.Printf("issue %d: classify stale lock: %v", issue.Number, err)
		}
		if rebooted {
			return r.requeue(ctx, issue, p, "agentloop: agent interrupted by host reboot; re-queued.")
		}
	}
	if !runOK {
		return r.fail(ctx, issue, "agentloop: issue was in progress but no agent run was found.")
	}
	if readErr != nil {
		return r.fail(ctx, issue, fmt.Sprintf("agentloop: could not read the agent output: %v", readErr))
	}
	if !res.Success {
		return r.fail(ctx, issue, failNote(res))
	}

	target, err := routeTarget(p, res.Route)
	if err != nil {
		return r.fail(ctx, issue, fmt.Sprintf("agentloop: %v", err))
	}

	_ = lock.Release(r.lockPath(issue.Number))
	if res.Text != "" {
		if err := r.Tracker.CreateComment(ctx, issue.Number, res.Text); err != nil {
			return err
		}
	}
	next := withLoopLabel(issue, target)
	if target == SupervisorLabel {
		// Routing to NeedSupervisor uses the same shape as a failure: drop the
		// loop/* label and add NeedSupervisor (preserving non-loop labels).
		next = withExtraLabel(issue, SupervisorLabel)
	}
	if err := r.Tracker.SetLabels(ctx, issue.Number, next); err != nil {
		return err
	}
	r.cleanup(issue.Number)
	return nil
}

// routeTarget picks the next label after a successful run. Empty route ->
// OutputLabel. A non-empty route must match a key in p.Routes; an unknown route
// is a configuration mismatch (the agent emitted a token the prompt does not
// declare) and is surfaced as an error so the caller routes to NeedSupervisor.
func routeTarget(p *config.Prompt, route string) (string, error) {
	if route == "" {
		return p.OutputLabel, nil
	}
	target, ok := p.Routes[route]
	if !ok {
		return "", fmt.Errorf("agent emitted unknown loop-route %q (prompt %s has no such route)", route, p.Name)
	}
	return target, nil
}

// rebootInterruption reports whether the latest run looks like the agent was
// cut off mid-stream rather than reporting a real outcome. It is true when
// there is no run dir, the output file is unreadable, or the parsed result
// contains no terminal frame at all (no stopReason and no JSON-RPC error).
// Combined with a pre-boot lockfile, this uniquely identifies a host reboot —
// a genuine in-band agent error has either an error message or a stopReason.
func rebootInterruption(runOK bool, res agent.Result, readErr error) bool {
	if !runOK || readErr != nil {
		return true
	}
	return res.StopReason == "" && res.ErrorMessage == ""
}

// lockWrittenBeforeBoot reports whether the per-issue lockfile was last written
// before the host's current boot time.
func (r *Runner) lockWrittenBeforeBoot(n int) (bool, error) {
	boot, err := r.bootTime()
	if err != nil {
		return false, err
	}
	return lock.WrittenBeforeBoot(r.lockPath(n), boot)
}

// requeue moves an issue from ProcessingLabel back to its prompt's InputLabel
// without adding NeedSupervisor. Used when an in-progress agent was interrupted
// by a host reboot (not a genuine crash), so the next tick picks it up like any
// freshly queued issue. The per-issue rate limit still applies on that next
// start, so a reboot loop cannot hammer the agent.
func (r *Runner) requeue(ctx context.Context, issue forges.Issue, p *config.Prompt, note string) error {
	_ = lock.Release(r.lockPath(issue.Number))
	if note != "" {
		if err := r.Tracker.CreateComment(ctx, issue.Number, note); err != nil {
			return err
		}
	}
	if err := r.Tracker.SetLabels(ctx, issue.Number, withLoopLabel(issue, p.InputLabel)); err != nil {
		return err
	}
	r.cleanup(issue.Number)
	return nil
}

// fail moves an issue to NeedSupervisor: release the lock, post note, drop the
// loop/ label and add SupervisorLabel.
func (r *Runner) fail(ctx context.Context, issue forges.Issue, note string) error {
	_ = lock.Release(r.lockPath(issue.Number))
	if note != "" {
		if err := r.Tracker.CreateComment(ctx, issue.Number, note); err != nil {
			return err
		}
	}
	if err := r.Tracker.SetLabels(ctx, issue.Number, withExtraLabel(issue, SupervisorLabel)); err != nil {
		return err
	}
	r.cleanup(issue.Number)
	return nil
}

// cleanup bounds disk usage after a terminal transition (success or failure):
// remove the per-issue clone and prune old run directories. Errors are logged,
// not returned — a cleanup failure must not flip a finished run's outcome. The
// per-issue lock has already been released and the agent has exited by the time
// cleanup runs, and the global lock guarantees no concurrent tick is cloning.
func (r *Runner) cleanup(n int) {
	// The lock is released; clear the prompt owner so reconcile does not later
	// treat a recycled meta dir as a live lock's prompt.
	_ = r.store(n).Delete(promptKey)
	if err := clone.Remove(r.cloneDir(n)); err != nil {
		log.Printf("issue %d: remove clone: %v", n, err)
	}
	if err := r.store(n).PruneRuns(meta.RateLimitWindow+cleanupRunMargin, cleanupKeepRuns, r.now()); err != nil {
		log.Printf("issue %d: prune runs: %v", n, err)
	}
}

func failNote(res agent.Result) string {
	if res.ErrorMessage != "" {
		return fmt.Sprintf("agentloop: the agent run failed: %s", res.ErrorMessage)
	}
	if res.StopReason != "" {
		return fmt.Sprintf("agentloop: the agent run ended without success (stopReason: %s).\n\n%s", res.StopReason, res.Text)
	}
	return "agentloop: the agent run did not complete (no result was produced)."
}

// start launches agents for the prompt's InputLabel issues, respecting the
// per-prompt concurrency limit (counted from the ProcessingLabel).
func (r *Runner) start(ctx context.Context, p *config.Prompt) error {
	processing, err := r.Tracker.ListIssuesByLabel(ctx, p.ProcessingLabel, false)
	if err != nil {
		return err
	}
	active := len(processing)
	if active >= p.Concurrency {
		return nil
	}

	inputs, err := r.Tracker.ListIssuesByLabel(ctx, p.InputLabel, p.OpenOnly)
	if err != nil {
		return err
	}
	// Process every eligible issue; collect per-issue errors so one issue that
	// fails to start does not block the rest. A failed start still consumed a
	// concurrency slot (the issue was moved to ProcessingLabel, or its state is
	// now uncertain), so count it as active.
	var errs []error
	for _, issue := range inputs {
		if active >= p.Concurrency {
			break
		}
		ok, err := r.eligible(issue)
		if err != nil {
			errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
			continue
		}
		if !ok {
			continue
		}
		if err := r.startOne(ctx, p, issue); err != nil {
			errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
		}
		active++
	}
	return errors.Join(errs...)
}

func (r *Runner) eligible(issue forges.Issue) (bool, error) {
	if !r.authorAllowed(issue) {
		return false, nil
	}
	if hasAny(issue, r.excluded()) {
		return false, nil
	}
	_, live, err := lock.IsHeldLive(r.lockPath(issue.Number))
	if err != nil {
		return false, err
	}
	if live {
		return false, nil // an agent is already active for this issue
	}
	return r.store(issue.Number).RateLimitOK(r.now())
}

func (r *Runner) startOne(ctx context.Context, p *config.Prompt, issue forges.Issue) error {
	n := issue.Number

	if err := clone.Ensure(ctx, r.Loop.Config.RepoURL, r.Loop.Config.HeadBranch, r.cloneDir(n)); err != nil {
		return err
	}
	// Make the clone push-capable: install a credential helper that resolves the
	// forge token at push time (see internal/gitcred). Skipped when HelperCmd is
	// empty (tests use file:// origins).
	if r.HelperCmd != "" {
		if err := gitcred.Install(ctx, r.cloneDir(n), r.HelperCmd); err != nil {
			return err
		}
	}
	// Move input -> processing before starting the agent (README order).
	if err := r.Tracker.SetLabels(ctx, n, withLoopLabel(issue, p.ProcessingLabel)); err != nil {
		return err
	}

	st := r.store(n)
	runDir, err := st.CreateRun(r.now())
	if err != nil {
		return err
	}
	promptText := agent.RenderPrompt(p.Body, agent.Issue{
		Number: n, Title: issue.Title, URL: issue.HTMLURL, Body: issue.Body,
	})
	promptPath, err := agent.WritePrompt(runDir, promptText)
	if err != nil {
		return err
	}
	// acpx runs with its cwd set to the clone (CloneDir), so a relative prompt
	// path would resolve against the clone and not be found. Pass an absolute
	// path. The lock Match below must use the same string that appears in the
	// agent's argv (/proc/pid/cmdline), so make it absolute here, once, for both.
	promptPath, err = filepath.Abs(promptPath)
	if err != nil {
		return err
	}

	pid, err := agent.Start(agent.StartSpec{
		Bin:        r.Bin,
		Config:     r.Acpx,
		CloneDir:   r.cloneDir(n),
		PromptPath: promptPath,
		OutputPath: filepath.Join(runDir, agent.OutputFile),
		StderrPath: filepath.Join(runDir, agent.StderrFile),
	})
	if err != nil {
		return err
	}

	// The lock matches on the unique prompt path, which appears in the agent
	// process's command line (acpx ... --file <promptPath>). This identifies
	// exactly this run, so a recycled PID cannot look "still alive".
	info := lock.Info{PID: pid, Match: promptPath}
	if err := lock.Write(r.lockPath(n), info); err != nil {
		return err
	}
	// Record which prompt owns this lock so reconcile can resolve a live lock
	// back to its ProcessingLabel without a tracker query.
	if err := st.Set(promptKey, p.Name); err != nil {
		return err
	}

	return r.watchStartup(ctx, p, issue, info)
}

// watchStartup watches a freshly started agent for CrashWatch. If the agent
// exits within that window (early crash or a fast run), its completion is
// handled immediately via finishOne; otherwise it is left running for a later
// tick. The "seen alive" guard tolerates the brief window before the process
// becomes observable in /proc.
func (r *Runner) watchStartup(ctx context.Context, p *config.Prompt, issue forges.Issue, info lock.Info) error {
	deadline := time.Now().Add(r.crashWatch())
	seenLive := false
	for time.Now().Before(deadline) {
		if lock.Live(info) {
			seenLive = true
		} else if seenLive {
			return r.finishOne(ctx, p, issue) // exited within the window
		}
		time.Sleep(r.crashPoll())
	}
	if !seenLive && !lock.Live(info) {
		return r.finishOne(ctx, p, issue) // never came up
	}
	return nil
}

// --- helpers ---

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Runner) bootTime() (time.Time, error) {
	if r.BootTime != nil {
		return r.BootTime()
	}
	return lock.BootTime()
}

func (r *Runner) crashWatch() time.Duration {
	if r.CrashWatch > 0 {
		return r.CrashWatch
	}
	return defaultCrashWatch
}

func (r *Runner) crashPoll() time.Duration {
	if r.CrashPoll > 0 {
		return r.CrashPoll
	}
	return defaultCrashPoll
}

func (r *Runner) cloneDir(n int) string {
	return filepath.Join(r.IssuesDir, strconv.Itoa(n))
}

func (r *Runner) metaDir(n int) string {
	return filepath.Join(r.IssuesDir, strconv.Itoa(n)+metaSuffix)
}

func (r *Runner) store(n int) *meta.Store {
	return meta.New(r.metaDir(n))
}

func (r *Runner) lockPath(n int) string {
	return filepath.Join(r.metaDir(n), lockFile)
}

func (r *Runner) authorAllowed(issue forges.Issue) bool {
	for _, u := range r.Loop.Config.Usernames {
		if issue.Author.Login == u {
			return true
		}
	}
	return false
}

func (r *Runner) excluded() []string {
	return append([]string{SupervisorLabel}, r.Loop.Config.ExclusionLabels...)
}
