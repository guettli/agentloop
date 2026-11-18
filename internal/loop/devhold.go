package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/envsnap"
	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/runstore"
)

// Developer takeover (#1516 B3). A developer opens an issue's PR branch in an
// IDE workspace; while they have it, the loop leaves the issue alone. When
// they hand it back, the next PR-feedback poll resumes the agent's coding
// session (same session name, so the conversation is kept) on the new branch
// tip, with a note about the developer's commits.
//
// The web UI writes both keys into the issue's meta dir (it runs in the same
// daemon process); the loop only reads the hold and consumes the handback.
//
// A takeover is only offered when the agent's last run ended cleanly — no live
// run, not on an InProcess label — so the session snapshot holds no stale code
// delta that the resumed run could replay over the developer's commits
// (runissue.go saves the code delta only for cut-short runs).

// DevHoldKey and DevHandbackKey are the per-issue meta keys of a takeover.
const (
	DevHoldKey     = "dev-hold"
	DevHandbackKey = "dev-handback"
)

// DevHold is the state of an issue a developer has taken over.
type DevHold struct {
	Owner     string    `json:"owner"`
	Workspace string    `json:"workspace,omitempty"`
	Branch    string    `json:"branch"`
	HeadSHA   string    `json:"headSha,omitempty"`
	Since     time.Time `json:"since"`
}

// DevHandback is a handed-back takeover waiting for the agent's next run.
type DevHandback struct {
	By      string    `json:"by"`
	At      time.Time `json:"at"`
	Since   time.Time `json:"since"`
	Branch  string    `json:"branch"`
	FromSHA string    `json:"fromSha,omitempty"`
	ToSHA   string    `json:"toSha,omitempty"`
	Message string    `json:"message,omitempty"`
}

// ErrDevHeld is returned by dispatch for an issue a developer has taken over.
var ErrDevHeld = errors.New("issue is taken over by a developer")

// ReadDevHold returns the issue's takeover, if any.
func ReadDevHold(st *meta.Store) (*DevHold, error) {
	return readJSONKey[DevHold](st, DevHoldKey)
}

// WriteDevHold stores the issue's takeover.
func WriteDevHold(st *meta.Store, h DevHold) error {
	return writeJSONKey(st, DevHoldKey, h)
}

// ReadDevHandback returns the issue's pending handback, if any.
func ReadDevHandback(st *meta.Store) (*DevHandback, error) {
	return readJSONKey[DevHandback](st, DevHandbackKey)
}

// WriteDevHandback stores a handback for the loop to deliver.
func WriteDevHandback(st *meta.Store, h DevHandback) error {
	return writeJSONKey(st, DevHandbackKey, h)
}

func readJSONKey[T any](st *meta.Store, key string) (*T, error) {
	v, ok, err := st.Get(key)
	if err != nil || !ok || strings.TrimSpace(v) == "" {
		return nil, err
	}
	var out T
	if err := json.Unmarshal([]byte(v), &out); err != nil {
		return nil, fmt.Errorf("meta %s: %w", key, err)
	}
	return &out, nil
}

func writeJSONKey(st *meta.Store, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return st.Set(key, string(b))
}

// devHeld reports whether a developer has taken issue n over. Any hold file
// counts, even an empty or unreadable one (meta writes are not atomic, so a
// rewrite is briefly empty): wrongly pausing an issue is recoverable, an
// agent pushing over a developer's work is not.
func (r *Runner) devHeld(n int) bool {
	_, ok, err := r.store(n).Get(DevHoldKey)
	if err != nil {
		slog.Error("read developer hold failed; treating the issue as held", "component", "loop", "issue", n, "err", err)
		return true
	}
	return ok
}

// gate orders a dispatch against a developer takeover of the same issue: the
// web UI and the loop run in one process, so a mutex is enough (#1516 B3).
type gate struct {
	mu           sync.Mutex
	lastDispatch time.Time
}

var issueGates sync.Map // "loop\x00n" -> *gate

func issueGate(loopName string, n int) *gate {
	g, _ := issueGates.LoadOrStore(fmt.Sprintf("%s\x00%d", loopName, n), &gate{})
	return g.(*gate)
}

// WithIssueGate runs fn while no dispatch can start on the issue. fn gets the
// time of the issue's last dispatch in this process (zero if none), which
// covers the moment between a run's start and its lock file being written.
func WithIssueGate(loopName string, n int, fn func(lastDispatch time.Time) error) error {
	g := issueGate(loopName, n)
	g.mu.Lock()
	defer g.mu.Unlock()
	return fn(g.lastDispatch)
}

// readDevHandbackRaw is ReadDevHandback that also returns the stored text, so
// the consumer deletes only what it delivered.
func readDevHandbackRaw(st *meta.Store) (*DevHandback, string, error) {
	v, ok, err := st.Get(DevHandbackKey)
	if err != nil || !ok || strings.TrimSpace(v) == "" {
		return nil, "", err
	}
	var h DevHandback
	if err := json.Unmarshal([]byte(v), &h); err != nil {
		return nil, "", fmt.Errorf("meta %s: %w", DevHandbackKey, err)
	}
	return &h, v, nil
}

// consumeDevHandback deletes the handback unless it changed since it was read
// (the developer took over and handed back again meanwhile): then the newer
// one, which already merges the older message, is delivered next time.
func consumeDevHandback(st *meta.Store, raw string) error {
	v, ok, err := st.Get(DevHandbackKey)
	if err != nil || !ok || v != raw {
		return err
	}
	return st.Delete(DevHandbackKey)
}

// dropDevHandback discards a handback that can no longer be delivered.
func (r *Runner) dropDevHandback(ctx context.Context, n int, raw, why string) {
	if err := consumeDevHandback(r.store(n), raw); err != nil {
		slog.ErrorContext(ctx, "drop developer handback", "component", "loop", "issue", n, "err", err)
		return
	}
	slog.InfoContext(ctx, "developer handback dropped", "component", "loop", "loop", r.Repo.Name, "issue", n, "reason", why)
}

// handbackPendingOn reports whether issue has a handback waiting for the
// PR-feedback poll of a prompt whose output label it carries. Only then does
// it hold back other prompts: an issue relabelled elsewhere is not blocked by
// a handback that cannot reach it there.
func (r *Runner) handbackPendingOn(issue forges.Issue) bool {
	if _, ok, err := r.store(issue.Number).Get(DevHandbackKey); err != nil || !ok {
		return false
	}
	labels := labelNames(issue)
	for _, p := range r.Repo.Prompts {
		if p.MaxPRFeedback > 0 && !p.UpdateIssueBody && p.OutputLabel != "" && slices.Contains(labels, p.OutputLabel) {
			return true
		}
	}
	return false
}

// stripSessionSnapshotCode removes the code delta from the session's
// environment snapshot (runissue.go restores it before the run).
func (r *Runner) stripSessionSnapshotCode(n int, session string) error {
	path := filepath.Join(runstore.SessionSnapshotKeyDir(filepath.Join(r.metaDir(n), "run-x"), session), runstore.SessionSnapshotFile)
	stripped, err := envsnap.StripCodeFile(path)
	if err != nil {
		return fmt.Errorf("strip code delta from %s: %w", path, err)
	}
	if stripped {
		slog.Info("developer handback: dropped the agent's older code delta from the session snapshot", "component", "loop", "issue", n, "session", session)
	}
	return nil
}

// devHandbackSection is the prompt section that tells the resumed agent what
// happened while the developer had the issue.
func devHandbackSection(h *DevHandback) string {
	var sb strings.Builder
	sb.WriteString("## A developer worked on this pull request\n\n")
	fmt.Fprintf(&sb, "@%s took this issue over in an IDE workspace on %s and handed it back to you on %s. ",
		h.By, h.Since.UTC().Format(time.RFC3339), h.At.UTC().Format(time.RFC3339))
	fmt.Fprintf(&sb, "Your clone may not be on that branch: run `git fetch origin %[1]s && git checkout -B %[1]s origin/%[1]s` first, "+
		"and push your changes to the same branch `%[1]s` (the open pull request).\n\n", h.Branch)
	switch {
	case h.FromSHA != "" && h.ToSHA != "" && h.FromSHA != h.ToSHA:
		fmt.Fprintf(&sb, "The branch moved from `%s` to `%s` in the meantime. Read the developer's commits (`git log -p %s..%s`; "+
			"if that range does not resolve, they rewrote history: compare with `git log -p origin/%s`) before you continue, "+
			"build on them, and do not revert them unless asked to.\n",
			h.FromSHA, h.ToSHA, h.FromSHA, h.ToSHA, h.Branch)
	case h.FromSHA != "" && h.FromSHA == h.ToSHA:
		fmt.Fprintf(&sb, "The branch is unchanged (`%s`): the developer pushed no commits.\n", h.ToSHA)
	default:
		sb.WriteString("Read the developer's latest commits on the branch before you continue; do not revert them unless asked to.\n")
	}
	if msg := strings.TrimSpace(h.Message); msg != "" {
		fmt.Fprintf(&sb, "\nThe developer's message:\n\n%s\n", msg)
	} else {
		sb.WriteString("\nThe developer left no message. Check whether the pull request is complete, continue where it is not, and summarise the state.\n")
	}
	return sb.String()
}
