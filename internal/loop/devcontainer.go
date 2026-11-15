package loop

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/agent"

	"github.com/guettli/agentloop/internal/clone"
	"github.com/guettli/agentloop/internal/meta"
)

// devcontainerConfigPath is the in-repo file whose presence turns a repo into a
// devcontainer-worker candidate. Shipping it is deliberately NOT sufficient to
// build the worker from it: for security an operator must additionally flip the
// per-repo devcontainer toggle in the Web UI (Config.Devcontainer). The
// dispatcher only overlays the envbuilder worker when that toggle is on
// (internal/k8s/dispatcher.go).
const devcontainerConfigPath = ".devcontainer/devcontainer.json"

// devcontainerPendingKey is the repo-level meta key set once the operator has
// been notified that the repo ships a devcontainer config while the UI toggle
// is still off. It dedupes the notification across ticks so the operator is
// told exactly once per sojourn in that state. The key is cleared as soon as
// the mismatch resolves (the toggle is turned on, or the file disappears) so a
// future recurrence notifies again.
const devcontainerPendingKey = "devcontainer-activation-pending"

// devcontainerCheckedKey records when the git-backed lookup last ran, and
// devcontainerCheckInterval throttles it. The devcontainer-in-git signal
// changes rarely (a repo adds or removes the file), so re-scanning every tick
// would force a clone-cache fetch on otherwise-idle repos for no benefit.
// Bounding the lookup to once per interval keeps the cost negligible while
// still catching the file being added/removed within an hour.
const (
	devcontainerCheckedKey    = "devcontainer-checked-at"
	devcontainerCheckInterval = time.Hour
	devcontainerTimeLayout    = "20060102T150405Z"
)

// reconcileDevcontainerActivation warns the operator, once, when a repo's git
// tree carries .devcontainer/devcontainer.json but the devcontainer worker-mode
// toggle is still off. Without this the devcontainer is silently ignored: the
// worker keeps building from the plain WorkerImage and the operator never
// learns an opt-in is waiting for them (issue #1078).
//
// The check leans on the shared clone cache (refreshed at most once per tick)
// and a targeted `git ls-tree` so it costs nothing beyond a local git call in
// steady state. A clone-cache / lookup failure is treated as "unknown" and
// never emits a false warning — the tick retries next time. A notification
// failure is logged and swallowed like every other supervisor alert; the
// dedupe mark is written only after a successful send so a transient failure is
// retried.
func (r *Runner) reconcileDevcontainerActivation(ctx context.Context) error {
	st := r.repoMetaStore()
	// Toggle on: the file (if any) is already being used. Clear any prior mark
	// so a later deactivation re-notifies.
	if r.Repo.Config.Devcontainer {
		return st.Delete(devcontainerPendingKey)
	}
	if !r.devcontainerCheckDue(st) {
		return nil
	}
	present, err := r.devcontainerInGit(ctx)
	if err != nil {
		// Transient (fetch failure, mirror lag, unresolvable head): skip rather
		// than risk a false "activation pending" warning. The check timestamp is
		// left unwritten so the next tick retries instead of waiting out the
		// throttle interval.
		slog.DebugContext(ctx, "devcontainer activation check skipped",
			"component", "loop", "loop", r.Repo.Name, "err", err)
		return nil
	}
	if err := st.Set(devcontainerCheckedKey, r.now().UTC().Format(devcontainerTimeLayout)); err != nil {
		return err
	}
	if !present {
		// No devcontainer config in git: clear any prior mark so re-adding the
		// file notifies again.
		return st.Delete(devcontainerPendingKey)
	}
	if _, already, err := st.Get(devcontainerPendingKey); err != nil {
		return err
	} else if already {
		return nil
	}
	slog.WarnContext(ctx, "repo ships .devcontainer/devcontainer.json but devcontainer mode is not activated",
		"component", "loop", "loop", r.Repo.Name)
	if r.Notifier != nil {
		title := fmt.Sprintf("[%s] devcontainer config found but not activated", r.Repo.Name)
		body := fmt.Sprintf("Repo %s ships %s in git, but the devcontainer worker mode toggle is still off.\n\n"+
			"For security agentloop does not build the worker from a repo-supplied devcontainer until an operator opts in. "+
			"Activate it in the Web UI (repo infra settings) if you want the per-issue worker built from the devcontainer; "+
			"otherwise the file is ignored and the plain worker image is used.",
			r.Repo.Name, devcontainerConfigPath)
		if err := r.Notifier.Notify(ctx, title, body); err != nil {
			slog.ErrorContext(ctx, "devcontainer activation notification failed",
				"component", "loop", "loop", r.Repo.Name, "err", err)
			return nil
		}
	}
	return st.Set(devcontainerPendingKey, r.now().UTC().Format(devcontainerTimeLayout))
}

// devcontainerCheckDue reports whether the throttled git-backed lookup should
// run this tick: true when it has never run or the last run is older than
// devcontainerCheckInterval. An unparseable/unreadable timestamp is treated as
// "due" so a corrupt mark never wedges the check permanently.
func (r *Runner) devcontainerCheckDue(st *meta.Store) bool {
	v, ok, err := st.Get(devcontainerCheckedKey)
	if err != nil || !ok {
		return true
	}
	last, err := time.Parse(devcontainerTimeLayout, v)
	if err != nil {
		return true
	}
	return r.now().UTC().Sub(last) >= devcontainerCheckInterval
}

// devcontainerInGit reports whether devcontainerConfigPath exists at the head
// of the shared clone cache. It refreshes the cache (memoised per tick) and
// resolves the head SHA before the targeted lookup so the answer reflects the
// current headBranch tip. Tests inject r.DevcontainerInGit to stay hermetic.
func (r *Runner) devcontainerInGit(ctx context.Context) (bool, error) {
	if r.DevcontainerInGit != nil {
		return r.DevcontainerInGit(ctx)
	}
	if err := r.ensureCloneCache(ctx); err != nil {
		return false, err
	}
	dir := r.cloneCacheDir()
	sha, err := clone.ResolveRef(ctx, dir, "origin/"+r.Repo.Config.HeadBranch)
	if err != nil {
		return false, err
	}
	return clone.PathExistsAtRef(ctx, dir, sha, devcontainerConfigPath)
}

// repoMetaStore is the loop-scoped (not per-issue) meta store, used for
// repo-level dedupe marks like devcontainerPendingKey. It sits in a dedicated
// sibling of IssuesDir so its key files are never mistaken for an issue dir.
func (r *Runner) repoMetaStore() *meta.Store {
	return meta.New(filepath.Join(filepath.Dir(r.IssuesDir), "repo-meta"))
}

// devcontainerDir is the directory envbuilder builds the environment from.
const devcontainerDir = ".devcontainer"

// prepareDevcontainer hands a devcontainer-mode loop's dispatcher the base
// branch's devcontainer ref, so its workers run the matching prebuilt image,
// or start one being built (#1516 A3). A ref that cannot be computed is
// passed as the zero ref, which keeps the envbuilder build; it never fails the
// tick. Nothing is computed unless the dispatcher wants it (prebuilds on).
func (r *Runner) prepareDevcontainer(ctx context.Context) {
	if !r.Repo.Config.Devcontainer {
		return
	}
	p, ok := r.dispatcher().(agent.DevcontainerPreparer)
	if !ok || !p.WantsDevcontainerRef() {
		return
	}
	ref, err := r.devcontainerRef(ctx)
	if err != nil {
		slog.DebugContext(ctx, "devcontainer ref unknown; workers build with envbuilder",
			"component", "loop", "loop", r.Repo.Name, "err", err)
		ref = agent.DevcontainerRef{}
	}
	p.UseDevcontainer(ctx, ref)
}

// devcontainerRef is the content key of .devcontainer/ at the head of the base
// branch, with that commit. See devcontainerKeyAt.
func (r *Runner) devcontainerRef(ctx context.Context) (agent.DevcontainerRef, error) {
	if r.DevcontainerRef != nil {
		return r.DevcontainerRef(ctx)
	}
	if err := r.ensureCloneCache(ctx); err != nil {
		return agent.DevcontainerRef{}, err
	}
	dir := r.cloneCacheDir()
	sha, err := clone.ResolveRef(ctx, dir, "origin/"+r.Repo.Config.HeadBranch)
	if err != nil {
		return agent.DevcontainerRef{}, err
	}
	key, err := devcontainerKeyAt(ctx, dir, sha)
	if err != nil || key == "" {
		return agent.DevcontainerRef{}, err
	}
	return agent.DevcontainerRef{Key: key, Commit: sha}, nil
}

// parentPathRE matches a ".." path segment: "..", "../x", "./..", "a/../b"
// — but not the dots of "Installing...".
var parentPathRE = regexp.MustCompile(`(^|["/\\\s])\.\.($|["/\\])`)

// devcontainerKeyAt is the git tree SHA of .devcontainer/ at sha: it changes
// exactly when a file in it changes. When the build can depend on files
// outside the directory, the key is the whole repo tree instead and changes
// with every commit: a JSON file in it mentions ".." (a build context or
// Dockerfile of the repo root, in any spelling), a symlink in it may point
// anywhere, or a JSON file is too large to inspect. "" (no error) means there
// is no .devcontainer/.
func devcontainerKeyAt(ctx context.Context, dir, sha string) (string, error) {
	tree, err := clone.TreeAt(ctx, dir, sha, devcontainerDir)
	if err != nil || tree == "" {
		return "", err
	}
	entries, err := clone.ListTreeAt(ctx, dir, sha, devcontainerDir)
	if err != nil {
		return "", err
	}
	reachesOut := false
	for _, e := range entries {
		if e.Mode == "120000" {
			reachesOut = true
			break
		}
		if !strings.HasSuffix(e.Path, ".json") {
			continue
		}
		content, tooLarge, err := clone.FileContentAt(ctx, dir, sha, e.Path)
		if err != nil {
			return "", err
		}
		if tooLarge || parentPathRE.Match(content) {
			reachesOut = true
			break
		}
	}
	if reachesOut {
		root, err := clone.TreeAt(ctx, dir, sha, "")
		if err != nil {
			return "", err
		}
		return "repo-tree:" + root, nil
	}
	return "devcontainer-tree:" + tree, nil
}
