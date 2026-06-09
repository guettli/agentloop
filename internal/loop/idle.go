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

// idleStateFile is the per-loop "pushme" state, stored next to issues/ so the
// per-issue cleanup never touches it. It tracks the most recent agent start
// across the whole loop and the most recent idle notification, so a long
// silence raises one alert per IdleAlertWindow instead of spamming every tick.
const idleStateFile = "idle.json"

// idleState is the on-disk shape of idleStateFile.
type idleState struct {
	// LastStart is when the runner most recently launched an agent for any
	// prompt in this loop. Zero on a freshly-installed loop until checkIdle
	// has run at least once.
	LastStart time.Time `json:"lastStart,omitempty"`

	// LastNotified is when the most recent idle alert was sent. Cleared on
	// any tick that starts an agent so a future silence re-alerts.
	LastNotified time.Time `json:"lastNotified,omitempty"`
}

// checkIdle emits the "pushme" warning when the loop has not launched any
// agent within IdleAlertWindow. Disabled when the window is 0 or no notifier
// is configured. State persists in loop-data/REPO-NAME/idle.json across ticks.
//
// On a freshly-installed loop the state file is absent: the first tick seeds
// LastStart so the operator does not get a false alarm immediately after
// install. Subsequent ticks compare against the persisted timestamp.
//
// The same window doubles as the re-alert dedup interval: once an alert goes
// out, a continued silence only re-notifies after another full window. This
// matches the supervisor-notification UX (one announcement per sojourn) while
// still surfacing a chronic outage every few hours instead of going quiet.
//
// Notification failures are logged but never returned: an unreachable SMTP
// server must not derail the tick. The dedupe timestamp is only persisted
// after a successful send, so transient failures get retried automatically
// on the next tick.
func (r *Runner) checkIdle(ctx context.Context) error {
	window := r.Loop.Config.IdleAlertWindow
	if window <= 0 || r.Notifier == nil {
		return nil
	}
	path := r.idleStatePath()
	state, err := readIdleState(path)
	if err != nil {
		return fmt.Errorf("read idle state: %w", err)
	}
	now := r.now()

	// First tick after install: seed LastStart so the operator does not get a
	// false alarm immediately. Continue updating below if this tick also
	// started an agent.
	seeded := false
	if state.LastStart.IsZero() {
		state.LastStart = now
		seeded = true
	}

	if r.stats.started > 0 {
		state.LastStart = now
		state.LastNotified = time.Time{}
		return writeIdleState(path, state)
	}

	if seeded {
		return writeIdleState(path, state)
	}

	idle := now.Sub(state.LastStart)
	if idle < window {
		return nil
	}
	if !state.LastNotified.IsZero() && now.Sub(state.LastNotified) < window {
		return nil
	}

	title := fmt.Sprintf("[%s] idle: no agent started in %s", r.Loop.Name, formatIdleDuration(idle))
	body := r.idleBody(idle)
	if err := r.Notifier.Notify(ctx, title, body); err != nil {
		log.Printf("idle notify loop %s: %s", r.Loop.Name, notify.JoinForLog(err))
		return nil
	}
	r.stats.idleAlerted++
	state.LastNotified = now
	return writeIdleState(path, state)
}

// idleBody renders a short notification body that names the loop, how long it
// has been idle, and what was visible on the input labels this tick, so the
// operator can decide between "no work labelled" and "agent is blocked".
func (r *Runner) idleBody(idle time.Duration) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Loop %s has not started any agent in %s.\n", r.Loop.Name, formatIdleDuration(idle))
	keys := make([]string, 0, len(r.stats.inputs))
	for k := range r.stats.inputs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	total := 0
	for _, k := range keys {
		total += r.stats.inputs[k]
	}
	if total == 0 {
		fmt.Fprintf(&b, "No issues carry any input label — add one to put the agent back to work.\n")
	} else {
		fmt.Fprintf(&b, "Open issues per input label this tick:\n")
		for _, k := range keys {
			fmt.Fprintf(&b, "  %s = %d\n", k, r.stats.inputs[k])
		}
		fmt.Fprintf(&b, "Agents are not starting despite labelled work — check rate-limit, concurrency, %s items, or the leader Pod log.\n", SupervisorLabel)
	}
	return strings.TrimRight(b.String(), "\n")
}

// formatIdleDuration rounds the idle duration to the nearest minute so the
// notification body and title read cleanly (e.g. "6h12m") instead of carrying
// nanosecond noise.
func formatIdleDuration(d time.Duration) string {
	if d < time.Minute {
		return d.Round(time.Second).String()
	}
	return d.Round(time.Minute).String()
}

func (r *Runner) idleStatePath() string {
	return filepath.Join(filepath.Dir(r.IssuesDir), idleStateFile)
}

func readIdleState(path string) (idleState, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return idleState{}, nil
	}
	if err != nil {
		return idleState{}, err
	}
	var s idleState
	if err := json.Unmarshal(data, &s); err != nil {
		return idleState{}, err
	}
	return s, nil
}

func writeIdleState(path string, s idleState) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}
