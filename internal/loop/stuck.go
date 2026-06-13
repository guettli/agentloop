package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/notify"
)

// stuckStateFile is the per-loop stuck-detector state, stored next to issues/
// so the per-issue cleanup never touches it. It tracks the first tick on which
// we observed an unexplained zero-start and the most recent notification, so a
// continuous stall raises one alert per StuckAlertWindow instead of spamming
// every tick. Persisted on disk (sibling of idle.json and cooldown.json) so a
// crash-looping leader is itself flagged: the timer survives the restart
// instead of starting over each tick (issue #390).
const stuckStateFile = "stuck.json"

// stuckState is the on-disk shape of stuckStateFile.
type stuckState struct {
	// FirstStuckAt is the wall-clock time of the earliest tick in the current
	// stuck run (inputs present, started=0, no other counter explains the
	// zero). Cleared on any tick that is no longer stuck.
	FirstStuckAt time.Time `json:"firstStuckAt,omitempty"`

	// LastNotified is when the most recent stuck alert was sent. Cleared on
	// any tick that is no longer stuck so a future stall re-alerts.
	LastNotified time.Time `json:"lastNotified,omitempty"`
}

// checkStuck emits the stuck-loop warning when a loop has visible input work
// but is failing to dispatch it. Disabled when StuckAlertWindow is 0 or no
// notifier is configured.
//
// Unlike checkIdle (which fires after a long absolute silence regardless of
// whether work is queued), checkStuck targets the credential-outage shape:
// inputs > 0 and started == 0 with no explanatory counter (skipped / waiting /
// rateLimited / cooldown). The cooldown check is performed against
// getCooldown, not the rateLimited counter alone, because a long cooldown set
// on a previous tick keeps the loop legitimately silent without re-asserting
// the counter every tick.
//
// State persists in loop-data/REPO-NAME/stuck.json across ticks and across
// restarts, so a crash-loop (which the in-memory tick state would otherwise
// hide) still alerts once the persisted FirstStuckAt timer crosses the
// window.
//
// Notification failures are logged but never returned: an unreachable SMTP
// server must not derail the tick. The dedupe timestamp is only persisted
// after a successful send, so transient failures get retried automatically on
// the next tick.
func (r *Runner) checkStuck(ctx context.Context) error {
	window := r.Loop.Config.StuckAlertWindow
	if window <= 0 || r.Notifier == nil {
		return nil
	}

	until, err := r.getCooldown()
	if err != nil {
		return fmt.Errorf("read cooldown: %w", err)
	}
	inCooldown := r.now().Before(until)

	stuck, totalInputs := isUnexplainedZero(r.stats, inCooldown)

	path := r.stuckStatePath()
	state, err := readStuckState(path)
	if err != nil {
		return fmt.Errorf("read stuck state: %w", err)
	}

	now := r.now()

	if !stuck {
		// Recovered (or never stuck this tick): clear the timer and the
		// dedupe stamp so a future stall starts a fresh window and alerts
		// cleanly. If no state was ever written we have nothing to clear —
		// avoid creating a no-op file just to hold two zero timestamps.
		if state.FirstStuckAt.IsZero() && state.LastNotified.IsZero() {
			return nil
		}
		return writeStuckState(path, stuckState{})
	}

	if state.FirstStuckAt.IsZero() {
		state.FirstStuckAt = now
		return writeStuckState(path, state)
	}

	stalled := now.Sub(state.FirstStuckAt)
	if stalled < window {
		return nil
	}
	if !state.LastNotified.IsZero() && now.Sub(state.LastNotified) < window {
		return nil
	}

	title := fmt.Sprintf("[%s] stuck: inputs=%d started=0 for %s",
		r.Loop.Name, totalInputs, formatIdleDuration(stalled))
	body := r.stuckBody(stalled, totalInputs)
	if err := r.Notifier.Notify(ctx, title, body); err != nil {
		log.Printf("stuck notify loop %s: %s", r.Loop.Name, notify.JoinForLog(err))
		return nil
	}
	r.stats.stuckAlerted++
	state.LastNotified = now
	return writeStuckState(path, state)
}

// isUnexplainedZero reports whether this tick's counters describe a stuck
// loop: input issues were visible but no agent started, and no other counter
// (skipped / waiting / rateLimited) and no active cooldown explained the
// zero. The second return value is the total number of input issues observed,
// for the notification body. Hoisted to a free function so the predicate can
// be unit-tested without spinning up a Runner.
func isUnexplainedZero(s *tickStats, inCooldown bool) (bool, int) {
	total := 0
	for _, v := range s.inputs {
		total += v
	}
	if total == 0 {
		return false, 0
	}
	if s.started > 0 {
		return false, total
	}
	if inCooldown {
		return false, total
	}
	if s.rateLimited > 0 {
		return false, total
	}
	// At least one input issue must be unaccounted for: when skipped + waiting
	// fully cover the inputs the zero-start is explained (every issue was
	// deliberately deferred) and we leave the alert off.
	if s.skipped+s.waiting >= total {
		return false, total
	}
	return true, total
}

// stuckBody renders a short notification body that names the loop, how long
// it has been stuck, the per-input-label breakdown, and the
// explained-vs-unexplained split so the operator can see at a glance whether
// the zero-starts are credentialed-out or just deferred.
func (r *Runner) stuckBody(stalled time.Duration, totalInputs int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Loop %s has %d input issue(s) but has started no agent in %s.\n",
		r.Loop.Name, totalInputs, formatIdleDuration(stalled))
	keys := make([]string, 0, len(r.stats.inputs))
	for k := range r.stats.inputs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Fprintf(&b, "Open issues per input label this tick:\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "  %s = %d\n", k, r.stats.inputs[k])
	}
	explained := r.stats.skipped + r.stats.waiting + r.stats.rateLimited
	unexplained := totalInputs - explained
	if unexplained < 0 {
		unexplained = 0
	}
	fmt.Fprintf(&b, "Explained zero-starts: skipped=%d waiting=%d rate_limited=%d.\n",
		r.stats.skipped, r.stats.waiting, r.stats.rateLimited)
	fmt.Fprintf(&b, "Unexplained zero-starts: %d.\n", unexplained)
	fmt.Fprintf(&b, "Grep the leader Pod log for `tick loop=%s started=0` to find the failing dispatch.",
		r.Loop.Name)
	return b.String()
}

func (r *Runner) stuckStatePath() string {
	return filepath.Join(filepath.Dir(r.IssuesDir), stuckStateFile)
}

func readStuckState(path string) (stuckState, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return stuckState{}, nil
	}
	if err != nil {
		return stuckState{}, err
	}
	var s stuckState
	if err := json.Unmarshal(data, &s); err != nil {
		return stuckState{}, err
	}
	return s, nil
}

func writeStuckState(path string, s stuckState) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}
