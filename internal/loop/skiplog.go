package loop

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/config"
)

// skipLoggedKey is the per-issue meta key recording the last "issue skipped"
// WARN: "<RFC 3339 time> <reason>". A skip is usually steady state (an excluded
// label stays until a human edits it), and logging it on every tick produced
// ~9,000 identical WARN records per issue per week — 73% of the fleet's WARN
// volume (issue #1489). So the WARN fires when an issue starts being skipped or
// the reason changes, and then again at most once per skipLogHeartbeat, which
// keeps one durable signal per parked issue. The per-tick count stays in the
// tick summary's skipped counter.
const skipLoggedKey = "skip-logged"

// skipLogHeartbeat is how often an unchanged skip is logged again at WARN.
const skipLogHeartbeat = 24 * time.Hour

// logIssueSkipped logs a per-issue skip at WARN on a change of reason or once
// per skipLogHeartbeat, and at DEBUG otherwise.
func (r *Runner) logIssueSkipped(ctx context.Context, p *config.Prompt, n int, reason string) error {
	st := r.store(n)
	prev, ok, err := st.Get(skipLoggedKey)
	if err != nil {
		return err
	}
	attrs := []any{"component", "loop", "loop", r.Repo.Name, "issue", n, "label", p.InputLabel, "reason", reason}
	if ok {
		at, prevReason, found := strings.Cut(strings.TrimSpace(prev), " ")
		t, perr := time.Parse(time.RFC3339, at)
		// The key is this code's own log throttle, not data to interpret: an
		// unreadable value (a torn write) is named once and overwritten below,
		// rather than failing every tick and bringing the noise back.
		if !found || perr != nil {
			slog.WarnContext(ctx, "unreadable skip-log state; resetting it", "component", "loop", "issue", n, "value", prev)
		} else if prevReason == reason && r.now().Sub(t) < skipLogHeartbeat {
			slog.DebugContext(ctx, "issue skipped", attrs...)
			return nil
		}
	}
	slog.WarnContext(ctx, "issue skipped", append(attrs, "repeat", "suppressed until the reason changes or "+skipLogHeartbeat.String()+" pass")...)
	return st.Set(skipLoggedKey, r.now().UTC().Format(time.RFC3339)+" "+reason)
}

// clearIssueSkipped ends a logged skip once the issue is eligible again, and
// says so once, so the WARN that started the skip has a matching end.
func (r *Runner) clearIssueSkipped(ctx context.Context, n int) error {
	st := r.store(n)
	if _, ok, err := st.Get(skipLoggedKey); err != nil || !ok {
		return err
	}
	slog.InfoContext(ctx, "issue no longer skipped", "component", "loop", "loop", r.Repo.Name, "issue", n)
	return st.Delete(skipLoggedKey)
}
