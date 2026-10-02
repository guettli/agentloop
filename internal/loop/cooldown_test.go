package loop

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/lock"
)

// setCooldown writes a bare loop-wide cooldown (no reason, scope or message).
// Production always records a classified cooldown via setRateLimitCooldown or
// setAuthCooldown, so this plain helper lives here for the tests that only care
// about the until-timestamp.
func (r *Runner) setCooldown(until time.Time) error {
	return r.writeCooldown(cooldownFile{Until: until})
}

// TestRateLimitWait covers the rate-limit classifier used in finishOne. It
// must fire on both signals: an explicit error.data.errorKind == "rate_limit"
// (newer acpx), and the message text alone (older acpx / bare-API errors
// where errorKind is unset — the case from issue #126 that was escalating
// runs to NeedSupervisor instead of waiting).
func TestRateLimitWait(t *testing.T) {
	now := time.Date(2026, 6, 7, 5, 0, 0, 0, time.UTC)

	t.Run("message text alone (errorKind empty) uses parsed reset", func(t *testing.T) {
		res := agent.Result{ErrorMessage: "Internal error: You've hit your limit · resets 9am (UTC)"}
		got, _, ok := rateLimitWait(res, now)
		if !ok {
			t.Fatal("ok = false, want true (message text alone must trigger detection)")
		}
		want := time.Date(2026, 6, 7, 9, 0, 0, 0, time.UTC)
		if !got.Equal(want) {
			t.Errorf("until = %v, want %v (parsed reset, no cap)", got, want)
		}
	})

	t.Run("errorKind without parseable text falls back to 30 minutes", func(t *testing.T) {
		res := agent.Result{ErrorKind: "rate_limit", ErrorMessage: "Internal error"}
		got, _, ok := rateLimitWait(res, now)
		if !ok {
			t.Fatal("ok = false, want true")
		}
		want := now.Add(30 * time.Minute)
		if !got.Equal(want) {
			t.Errorf("until = %v, want %v (30-minute fallback)", got, want)
		}
	})

	t.Run("unrelated failure does not trigger", func(t *testing.T) {
		res := agent.Result{ErrorMessage: "boom"}
		if _, _, ok := rateLimitWait(res, now); ok {
			t.Error("ok = true on unrelated failure, want false")
		}
	})

	t.Run("explicit kind plus parseable text uses parsed reset (capped at max)", func(t *testing.T) {
		// The parsed reset is 9:30pm on the same day, 16.5h from now — well
		// past the 6h guard-rail, so the returned time clamps to now+6h.
		res := agent.Result{
			ErrorKind:    "rate_limit",
			ErrorMessage: "Internal error: You've hit your limit · resets 9:30pm (UTC)",
		}
		got, _, ok := rateLimitWait(res, now)
		if !ok {
			t.Fatal("ok = false")
		}
		want := now.Add(rateLimitMaxWait)
		if !got.Equal(want) {
			t.Errorf("until = %v, want %v (guard-rail cap)", got, want)
		}
	})

	t.Run("parsed reset time less than 30 minutes is preserved", func(t *testing.T) {
		res := agent.Result{ErrorMessage: "Internal error: You've hit your limit · resets 5:15am (UTC)"}
		got, _, ok := rateLimitWait(res, now)
		if !ok {
			t.Fatal("ok = false")
		}
		want := time.Date(2026, 6, 7, 5, 15, 0, 0, time.UTC)
		if !got.Equal(want) {
			t.Errorf("until = %v, want %v", got, want)
		}
	})

	// Regression for #935: a parsed reset a few hours out must be honoured
	// verbatim. Pre-#935 rateLimitWait capped every parsed reset at 30
	// minutes, so the scheduler burned worker slots on retry storms against
	// a still-closed window until wall-clock finally passed the true reset
	// — 44% of runs in the 2026-07-15..19 retro window were wasted this way.
	t.Run("parsed reset 4h out is preserved (not capped at 30m)", func(t *testing.T) {
		res := agent.Result{
			ErrorKind:    "rate_limit",
			ErrorMessage: "Internal error: You're out of extra usage · resets 9am (UTC)",
		}
		got, _, ok := rateLimitWait(res, now)
		if !ok {
			t.Fatal("ok = false")
		}
		want := time.Date(2026, 6, 7, 9, 0, 0, 0, time.UTC)
		if !got.Equal(want) {
			t.Errorf("until = %v, want %v (parsed 4h reset must not be capped at 30m)", got, want)
		}
		if delta := got.Sub(now); delta < 4*time.Hour {
			t.Errorf("until - now = %v, want ≥ 4h (parsed reset must not shrink to the old 30m cap)", delta)
		}
	})
}

// TestIsPureRateLimit pins the gate that finishOne uses to decide whether
// dropping the run directory on a rate-limit finish is safe (issue #940).
// Any evidence of billable work — input tokens, output tokens, or a reported
// cost — keeps the dir; only zero-on-all-three drops it.
func TestIsPureRateLimit(t *testing.T) {
	cases := []struct {
		name string
		res  agent.Result
		want bool
	}{
		{"zero everywhere", agent.Result{ErrorKind: "rate_limit"}, true},
		{"input tokens spent", agent.Result{ErrorKind: "rate_limit", InputTokens: 1}, false},
		{"output tokens spent", agent.Result{ErrorKind: "rate_limit", OutputTokens: 1}, false},
		{"cost recorded", agent.Result{ErrorKind: "rate_limit", CostUSD: 0.01}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isPureRateLimit(c.res); got != c.want {
				t.Errorf("isPureRateLimit(%+v) = %v, want %v", c.res, got, c.want)
			}
		})
	}
}

func TestRunnerCooldown(t *testing.T) {
	tmp, err := os.MkdirTemp("", "agentloop-cooldown-test")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	runner := &Runner{
		IssuesDir: filepath.Join(tmp, "issues"),
	}

	// Default should be zero time / not in cooldown
	until, err := runner.getCooldown()
	if err != nil {
		t.Fatal(err)
	}
	if !until.IsZero() {
		t.Errorf("expected zero time, got %v", until)
	}

	// Set cooldown
	cooldownTime := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	if err := runner.setCooldown(cooldownTime); err != nil {
		t.Fatal(err)
	}

	// Read it back
	got, err := runner.getCooldown()
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(cooldownTime) {
		t.Errorf("got %v, want %v", got, cooldownTime)
	}
}

// TestRateLimitWaitWeekly covers the weekly-limit path (issue #1145): the scope
// is classified as weekly and the parsed reset — a named date days out — is
// honoured under the wider weekly guard-rail rather than clamped to the 6h
// hourly cap.
func TestRateLimitWaitWeekly(t *testing.T) {
	now := time.Date(2026, 8, 24, 6, 0, 0, 0, time.UTC)
	res := agent.Result{
		ErrorKind:    "rate_limit",
		ErrorMessage: "Internal error: You've hit your weekly limit · resets Aug 27, 9am (UTC)",
	}
	got, scope, ok := rateLimitWait(res, now)
	if !ok {
		t.Fatal("ok = false, want true")
	}
	if scope != agent.RateLimitScopeWeekly {
		t.Errorf("scope = %q, want %q", scope, agent.RateLimitScopeWeekly)
	}
	want := time.Date(2026, 8, 27, 9, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Errorf("until = %v, want %v (weekly reset must not clamp to the 6h hourly cap)", got, want)
	}
}

// TestSetRateLimitCooldownPersistsScopeAndMessage pins that a rate-limit
// cooldown records the quota scope and the original (account-stripped) message
// so the Web UI banner can name the limit and echo Claude's text (issue #1145).
func TestSetRateLimitCooldownPersistsScopeAndMessage(t *testing.T) {
	tmp, err := os.MkdirTemp("", "agentloop-rl-cooldown-test")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	runner := &Runner{IssuesDir: filepath.Join(tmp, "issues")}
	until := time.Date(2026, 8, 27, 9, 0, 0, 0, time.UTC)
	msg := "You've hit your weekly limit · resets Aug 27, 9am (UTC)"
	if err := runner.setRateLimitCooldown(until, agent.RateLimitScopeWeekly, msg); err != nil {
		t.Fatal(err)
	}
	cd, err := runner.readCooldown()
	if err != nil {
		t.Fatal(err)
	}
	if cd.Scope != agent.RateLimitScopeWeekly {
		t.Errorf("Scope = %q, want %q", cd.Scope, agent.RateLimitScopeWeekly)
	}
	if cd.Message != msg {
		t.Errorf("Message = %q, want %q", cd.Message, msg)
	}
	if cd.Reason != "" {
		t.Errorf("Reason = %q, want empty (a rate-limit cooldown is not an auth hold)", cd.Reason)
	}
}

// TestRateLimitMessageStripsAccount pins that the operator's account email is
// stripped from the message before it is persisted / surfaced (issue #574),
// while the rest of Claude's text is preserved verbatim (issue #1145).
func TestRateLimitMessageStripsAccount(t *testing.T) {
	res := agent.Result{
		ErrorMessage: "You've hit your weekly limit · resets Aug 27, 9am (UTC) (account: secret@example.com)",
	}
	got := rateLimitMessage(res)
	want := "You've hit your weekly limit · resets Aug 27, 9am (UTC)"
	if got != want {
		t.Errorf("rateLimitMessage = %q, want %q", got, want)
	}
}

// TestStartCooldownSkipSurfacesInBody is the #916 regression test: an input
// issue blocked by the loop-wide cooldown must NOT collect a comment on every
// tick. The pause is surfaced by the agentloop:waitstate chip at the top of
// the body instead, and the chip is rewritten in place on every tick so a
// shifting "until" timestamp updates without appending anything.
//
// Was TestStartCommentsOnCooldownSkip before #916 — that test's contract was
// backwards (repeat comments were considered a feature). The new contract is
// zero comments, and the chip carries the "resumes at …" note.
func TestStartCooldownSkipSurfacesInBody(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	r := newRunner(t, f, "")

	until := now().Add(2 * time.Hour)
	if err := r.setCooldown(until); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.comments[1]) != 0 {
		t.Fatalf("cooldown pause must not create comments, got %v", f.comments[1])
	}
	body := f.issues[1].Body
	if !strings.Contains(body, "🚦 paused — Anthropic quota resumes at "+until.UTC().Format(time.RFC3339)) {
		t.Errorf("wait-state chip missing rate-limit note for until=%s, body=\n%s", until.UTC().Format(time.RFC3339), body)
	}

	// A second tick in the same cooldown still creates no comments — the
	// chip is idempotent.
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run #2: %v", err)
	}
	if len(f.comments[1]) != 0 {
		t.Fatalf("second tick must not create a comment either, got %v", f.comments[1])
	}

	// A fresh cooldown event with a different until-time must update the
	// chip in place — the old rate-limit line goes, the new one takes over.
	fresh := until.Add(time.Hour)
	if err := r.setCooldown(fresh); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run #3: %v", err)
	}
	if len(f.comments[1]) != 0 {
		t.Fatalf("a bumped cooldown must not create a comment either, got %v", f.comments[1])
	}
	body = f.issues[1].Body
	if strings.Contains(body, until.UTC().Format(time.RFC3339)) {
		t.Errorf("stale until timestamp still in body after cooldown was refreshed, body=\n%s", body)
	}
	if !strings.Contains(body, "🚦 paused — Anthropic quota resumes at "+fresh.UTC().Format(time.RFC3339)) {
		t.Errorf("wait-state chip missing refreshed rate-limit note for until=%s, body=\n%s", fresh.UTC().Format(time.RFC3339), body)
	}
}

// TestRateLimitFinishNoComment is the #916 regression test for the finishOne
// rate-limit path. When a run hits the Anthropic quota, finishOne must park
// the loop in a cooldown without creating a per-issue comment — the pause is
// surfaced by the wait-state chip at the top of the issue body instead. This
// replaces the old #574 assertion (the account-email stripping in the now-
// deleted comment); the account email cannot leak into an unposted comment.
func TestRateLimitFinishNoComment(t *testing.T) {
	origHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", origHome) }()

	tmp, err := os.MkdirTemp("", "agentloop-test-home")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	_ = os.Setenv("HOME", tmp)

	const email = "tilldu@googlemail.com"
	mockConfig := `{"oauthAccount":{"emailAddress":"` + email + `"}}`
	if err := os.WriteFile(filepath.Join(tmp, ".claude.json"), []byte(mockConfig), 0o644); err != nil {
		t.Fatal(err)
	}

	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	// errorKind=rate_limit triggers ParseResult's account-suffix injection —
	// which is fine because nothing gets posted publicly any more.
	out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Internal error: You're out of extra usage · resets 1pm (UTC)","data":{"errorKind":"rate_limit"}}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.comments[1]) != 0 {
		t.Fatalf("rate-limit finish must not post a comment (#916); got %v", f.comments[1])
	}
	// The cooldown must have been armed regardless — the chip depends on it.
	cd, err := r.readCooldown()
	if err != nil {
		t.Fatalf("readCooldown: %v", err)
	}
	if cd.Until.IsZero() {
		t.Fatal("cooldown must be set after a rate-limit finish")
	}
	// And the wait-state chip must have taken over the top of the body.
	body := f.issues[1].Body
	if !strings.Contains(body, "🚦 paused — Anthropic quota resumes at "+cd.Until.UTC().Format(time.RFC3339)) {
		t.Errorf("wait-state chip missing rate-limit note for until=%s, body=\n%s", cd.Until.UTC().Format(time.RFC3339), body)
	}
	// The account-email must not leak into the body (the old comment path
	// stripped it before posting; the chip only carries the reset timestamp,
	// so this is a pin against a regression that inlines res.ErrorMessage).
	if strings.Contains(body, email) {
		t.Errorf("wait-state chip must not contain the account email: %s", body)
	}

	// #940: a pure rate-limit hit with zero cost did no billable work, so
	// the per-run directory is dropped instead of persisted. The cooldown
	// record and the wait-state chip carry all the info a retro needs, and
	// dropping the dir keeps issues/N.meta/ clean during a long quota hold.
	if _, err := os.Stat(runDir); !os.IsNotExist(err) {
		t.Errorf("pure rate-limit finish must drop the run dir (#940); stat(%s) err = %v", runDir, err)
	}
}

// TestRateLimitFinishWithTokensKeepsRunDir pins the #940 counterpart: a
// rate-limit-classified failure that DID spend tokens before erroring keeps
// its run directory (and its run-stats.json) so the cost stays auditable.
// Only pure zero-work rate-limit hits are dropped.
func TestRateLimitFinishWithTokensKeepsRunDir(t *testing.T) {
	origHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", origHome) }()
	_ = os.Setenv("HOME", t.TempDir())

	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	// A session/update carrying a non-zero usage_update before the terminal
	// rate-limit error — the run spent tokens before hitting the wall.
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"usage_update","used":100,"size":200000,"_meta":{"usage":{"inputTokens":1000,"outputTokens":50}}}}}` + "\n" +
		`{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Internal error: You're out of extra usage · resets 1pm (UTC)","data":{"errorKind":"rate_limit"}}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Cooldown was still armed — this is still a rate-limit park.
	cd, err := r.readCooldown()
	if err != nil {
		t.Fatalf("readCooldown: %v", err)
	}
	if cd.Until.IsZero() {
		t.Fatal("cooldown must be set after a rate-limit finish")
	}

	// But the run dir must stay so the tokens spent are auditable.
	if _, err := os.Stat(runDir); err != nil {
		t.Fatalf("token-spending rate-limit finish must keep the run dir (#940); stat: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "run-stats.json")); err != nil {
		t.Errorf("run-stats.json must still be written when the run spent tokens (#940): %v", err)
	}
}

// TestRateLimitFailureFromStderr covers the classifier added for issue #792:
// rateLimitFailure must find a quota error that only reached the run's stderr,
// and must stay silent when there is none. Before this, such a run fell through
// to the transient branch (acpx's startup wrapper matches
// agent.transientErrorRE) and retried against a quota that had not reset.
func TestRateLimitFailureFromStderr(t *testing.T) {
	nowT := time.Date(2026, 6, 7, 5, 0, 0, 0, time.UTC)
	const wrapper = "Session queue owner failed to start for session b3b30f91"

	cases := []struct {
		name       string
		res        agent.Result
		stderr     string
		wantOK     bool
		wantStderr bool
		wantUntil  time.Time
		wantScope  string
		wantMsg    string
	}{
		{
			name:      "result carries the quota error",
			res:       agent.Result{ErrorMessage: "You're out of extra usage · resets 9am (UTC)"},
			stderr:    "[acpx] starting session\n",
			wantOK:    true,
			wantUntil: time.Date(2026, 6, 7, 9, 0, 0, 0, time.UTC),
			wantMsg:   "You're out of extra usage · resets 9am (UTC)",
		},
		{
			name:       "startup wrapper hides the quota error on stderr",
			res:        agent.Result{ErrorMessage: wrapper},
			stderr:     "[acpx] starting session\nYou're out of extra usage · resets 9am (UTC)\n",
			wantOK:     true,
			wantStderr: true,
			wantUntil:  time.Date(2026, 6, 7, 9, 0, 0, 0, time.UTC),
			wantMsg:    "You're out of extra usage · resets 9am (UTC)",
		},
		{
			name:       "weekly scope is read off the stderr line too",
			res:        agent.Result{ErrorMessage: wrapper},
			stderr:     "Claude AI usage limit reached · weekly limit · resets Jun 10, 3pm (UTC)\n",
			wantOK:     true,
			wantStderr: true,
			wantUntil:  time.Date(2026, 6, 10, 15, 0, 0, 0, time.UTC),
			wantScope:  agent.RateLimitScopeWeekly,
			wantMsg:    "Claude AI usage limit reached · weekly limit · resets Jun 10, 3pm (UTC)",
		},
		{
			name:   "startup wrapper with a non-quota cause stays unclassified",
			res:    agent.Result{ErrorMessage: wrapper},
			stderr: "EACCES: permission denied, mkdir '/home/agent/.acpx/queues'\n",
		},
		{
			name:   "a genuine tool failure is not a quota hit",
			res:    agent.Result{ErrorMessage: "tool 'bash' exited with status 2"},
			stderr: "make: *** [check] Error 2\n",
		},
		// The gate (agent.CauseOnlyOnStderr) at work: an agent that hit a
		// per-request 429, printed the quota line, retried past it and failed
		// much later on something substantive still has that stale line in the
		// 16 KiB tail. Parking the whole loop on it — for up to six hours,
		// against a wall that is no longer there — is exactly the false-park
		// class of #801/#815. The substantive error must escalate.
		{
			name:   "a stale quota line behind a substantive error does not park",
			res:    agent.Result{ErrorMessage: "tool 'bash' exited with status 2"},
			stderr: "You're out of extra usage · resets 9am (UTC)\nretrying...\nmake: *** [check] Error 2\n",
		},
		{
			name:   "no stderr at all",
			res:    agent.Result{ErrorMessage: wrapper},
			stderr: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runDir := t.TempDir()
			if tc.stderr != "" {
				if err := os.WriteFile(filepath.Join(runDir, agent.StderrFile), []byte(tc.stderr), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			got, ok := rateLimitFailure(tc.res, runDir, nowT)
			if ok != tc.wantOK {
				t.Fatalf("rateLimitFailure ok = %v, want %v (verdict %+v)", ok, tc.wantOK, got)
			}
			if !ok {
				return
			}
			if !got.Until.Equal(tc.wantUntil) {
				t.Errorf("Until = %v, want %v", got.Until, tc.wantUntil)
			}
			if got.Scope != tc.wantScope {
				t.Errorf("Scope = %q, want %q", got.Scope, tc.wantScope)
			}
			if got.Message != tc.wantMsg {
				t.Errorf("Message = %q, want %q", got.Message, tc.wantMsg)
			}
			if got.FromStderr != tc.wantStderr {
				t.Errorf("FromStderr = %v, want %v", got.FromStderr, tc.wantStderr)
			}
		})
	}
}

// TestStderrOnlyRateLimitParksInsteadOfRetrying is the end-to-end #792
// regression: a run whose output.json carries only acpx's startup wrapper but
// whose stderr names an Anthropic quota reset must park the loop in a
// rate-limit cooldown — not burn a restart against a wall that will not move
// until the quota resets. Compare TestQueueOwnerStartFailureRetriesInsteadOfAuthHold,
// which pins that the SAME wrapper with a non-quota stderr still retries.
func TestStderrOnlyRateLimitParksInsteadOfRetrying(t *testing.T) {
	origHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", origHome) }()
	_ = os.Setenv("HOME", t.TempDir())

	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))

	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Session queue owner failed to start for session b3b30f91-7cb3-4133-be3e-c2e4269addcd"}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	stderr := "[acpx] session agentloop-issue-1 (b3b30f91) · /data · agent starting\n" +
		"You're out of extra usage · resets 9am (UTC)\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.StderrFile), []byte(stderr), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	cd, err := r.readCooldown()
	if err != nil {
		t.Fatalf("readCooldown: %v", err)
	}
	if cd.Until.IsZero() {
		t.Fatal("a quota error on stderr must park the loop in a rate-limit cooldown (#792)")
	}
	if cd.Reason == cooldownReasonAuth {
		t.Errorf("a quota error must not arm an AUTH hold; cooldown = %+v", cd)
	}

	// Parked, not retried: the issue goes back to its input label with the
	// restart budget untouched, and no human is summoned.
	labels := labelsOf(f, 1)
	if contains(labels, SupervisorLabel) {
		t.Errorf("a self-clearing quota hit must not escalate to %s, got %v", SupervisorLabel, labels)
	}
	if v, ok, _ := r.store(1).Get(restartsKey); ok && v != "0" {
		t.Errorf("restart counter = %q, want unset/0 — a quota park must not burn a restart", v)
	}

	// The run dir is the only place the quota message survives, so it must not
	// be pruned as a "pure" zero-cost rate-limit hit would be (#940).
	if _, err := os.Stat(filepath.Join(runDir, agent.StderrFile)); err != nil {
		t.Errorf("stderr-classified rate-limit park must keep the run dir: %v", err)
	}
}

// TestAuthHoldParksLoop is the issue #733 regression test: a genuine Claude 401
// must park the loop in cooldown, return the issue to its InputLabel and post a
// single "reauth needed" comment — not escalate the issue to NeedSupervisor and
// burn a restart-budget slot the way a genuine failure would.
//
// A real 401 is the ONLY thing that may reach this path. See
// TestQueueOwnerStartFailureRetriesInsteadOfAuthHold for the counterpart that
// pins what must not (issue #801).
func TestAuthHoldParksLoop(t *testing.T) {
	// Isolate HOME so a real developer-machine .credentials.json cannot
	// accidentally auto-release the auth cooldown during the test.
	origHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", origHome) }()
	_ = os.Setenv("HOME", t.TempDir())

	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Internal error: Failed to authenticate. API Error: 401 Invalid authentication credentials"}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Loop must be in cooldown, and the cooldown must carry the auth reason
	// so eligibility can auto-release it on Web UI reconnect.
	cd, err := r.readCooldown()
	if err != nil {
		t.Fatalf("readCooldown: %v", err)
	}
	if cd.Reason != cooldownReasonAuth {
		t.Errorf("cooldown reason = %q, want %q", cd.Reason, cooldownReasonAuth)
	}
	if cd.Until.IsZero() {
		t.Error("cooldown until must be set (backstop)")
	}

	// The issue must be back on its InputLabel, NOT on NeedSupervisor.
	labels := labelsOf(f, 1)
	if !contains(labels, "loop/plan") {
		t.Errorf("issue must be returned to InputLabel, got %v", labels)
	}
	if contains(labels, SupervisorLabel) {
		t.Errorf("issue must NOT carry %s on an auth failure, got %v", SupervisorLabel, labels)
	}

	// Exactly one comment on the originating issue, and it must name the
	// re-auth condition rather than a rate limit.
	if len(f.comments[1]) != 1 {
		t.Fatalf("expected one park comment, got %v", f.comments[1])
	}
	c := f.comments[1][0]
	if !strings.Contains(strings.ToLower(c), "re-authentication") {
		t.Errorf("park comment must name the re-auth condition: %q", c)
	}
}

// TestQueueOwnerStartFailureRetriesInsteadOfAuthHold is the issue #801
// regression test, and it inverts the assertion #787 used to make here.
//
// When acpx cannot start its queue owner, the result carries a generic startup
// wrapper ("Session queue owner failed to start for session <uuid>") and the
// stderr tail carries acpx's session banner, whose trailing field reads "agent
// needs reconnect". #787 read that banner as the "real cause" and parked the
// whole fleet in an auth cooldown.
//
// It is not a cause at all: the banner is acpx's SessionConnectionStatus and
// says only that no queue owner is running for this session yet — true on every
// run we make, including the successful ones. Parking on it took three loops
// down while the Claude credential was provably healthy, told the operator to
// re-authenticate, and then re-armed the hold each time they did.
//
// The run must be retried against the same session — never parked in an auth
// cooldown on the strength of the banner. See transientErrorRE for the honest
// rationale behind the retry itself now that the 2026-07-12/13 outage is
// understood (deterministic permission failure, fixed at the mount in #814
// and caught before acpx runs by the worker preflight in #816).
func TestQueueOwnerStartFailureRetriesInsteadOfAuthHold(t *testing.T) {
	origHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", origHome) }()
	_ = os.Setenv("HOME", t.TempDir())

	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))

	// A restart dispatches a fresh acpx run in the existing clone against the
	// persisted session, so both must be present for the retry path to engage.
	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Session queue owner failed to start for session b3b30f91-7cb3-4133-be3e-c2e4269addcd"}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	stderr := "[acpx] starting session\n" +
		"[acpx] session agentloop-agentloop-issue-799 (b3b30f91-7cb3-4133-be3e-c2e4269addcd) · /data/agentloop/agentloop/issues/799 · agent needs reconnect\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.StderrFile), []byte(stderr), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// The loop must NOT be parked: no cooldown at all, and above all not an
	// auth one. This is the assertion that would have caught the outage.
	cd, err := r.readCooldown()
	if err != nil {
		t.Fatalf("readCooldown: %v", err)
	}
	if cd.Reason == cooldownReasonAuth {
		t.Errorf("acpx queue-owner startup failure must not park the loop in an auth cooldown (issue #801); cooldown = %+v", cd)
	}
	if !cd.Until.IsZero() {
		t.Errorf("acpx queue-owner startup failure must not park the loop at all; cooldown until = %v", cd.Until)
	}

	// It is retried against the same session, not escalated to a human.
	labels := labelsOf(f, 1)
	if !contains(labels, "loop/plan-in-process") {
		t.Errorf("issue must stay in-process for the retry, got %v", labels)
	}
	if contains(labels, SupervisorLabel) {
		t.Errorf("issue must NOT carry %s for a transient startup failure, got %v", SupervisorLabel, labels)
	}
	if v, ok, _ := r.store(1).Get(restartsKey); !ok || v != "1" {
		t.Errorf("restart counter = (%q, %v), want (\"1\", true) — the run should be retried", v, ok)
	}

	// And the operator is never told to re-authenticate a healthy credential.
	for _, c := range f.comments[1] {
		if strings.Contains(strings.ToLower(c), "re-authentication") {
			t.Errorf("must not ask the operator to re-authenticate on a queue-owner failure: %q", c)
		}
	}
}

// TestSuccessfulRunWithReconnectBannerDoesNotPark guards the plain case: acpx
// writes its "agent needs reconnect" banner to stderr on runs that succeed
// (issue #801 — it is printed on 100% of runs). A successful run must be
// completely unaffected by it.
func TestSuccessfulRunWithReconnectBannerDoesNotPark(t *testing.T) {
	origHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", origHome) }()
	_ = os.Setenv("HOME", t.TempDir())

	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"All done"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	stderr := "[acpx] session agentloop-agentloop-issue-1 (b3b30f91) · /data/agentloop/agentloop/issues/1 · agent needs reconnect\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.StderrFile), []byte(stderr), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	cd, err := r.readCooldown()
	if err != nil {
		t.Fatalf("readCooldown: %v", err)
	}
	if !cd.Until.IsZero() || cd.Reason == cooldownReasonAuth {
		t.Errorf("a successful run must never park the loop, cooldown = %+v", cd)
	}
	labels := labelsOf(f, 1)
	if contains(labels, SupervisorLabel) {
		t.Errorf("a successful run must not escalate, labels = %v", labels)
	}
	if !contains(labels, "loop/plan-done") {
		t.Errorf("a successful run must advance to the done label, got %v", labels)
	}
}

// TestAuthHoldDoesNotBurnRestartBudget verifies that a second genuine auth
// failure does not escalate: the restart budget stays untouched (finishOne
// short circuits to handleAuthHold before maybeRestart can fire) and the loop
// stays parked without adding NeedSupervisor.
func TestAuthHoldDoesNotBurnRestartBudget(t *testing.T) {
	origHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", origHome) }()
	_ = os.Setenv("HOME", t.TempDir())

	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Internal error: Failed to authenticate. API Error: 401 Invalid authentication credentials"}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	count, err := readRestartCount(r.store(1))
	if err != nil {
		t.Fatalf("readRestartCount: %v", err)
	}
	if count != 0 {
		t.Errorf("restart counter = %d, want 0 — auth-hold must not burn per-issue restart budget", count)
	}
	if contains(labelsOf(f, 1), SupervisorLabel) {
		t.Errorf("issue must NOT carry %s after an auth-only failure, got %v", SupervisorLabel, labelsOf(f, 1))
	}
}

// writeCreds writes a .credentials.json under home with the given access
// token and expiry, creating .claude/ as needed.
func writeCreds(t *testing.T, home, token string, expiresAt time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	creds := `{"claudeAiOauth":{"accessToken":"` + token + `","expiresAt":` +
		strconv.FormatInt(expiresAt.UnixMilli(), 10) + `}}`
	path := filepath.Join(home, ".claude", ".credentials.json")
	if err := os.WriteFile(path, []byte(creds), 0o644); err != nil {
		t.Fatal(err)
	}
	mtime := now().Add(-10 * time.Minute)
	_ = os.Chtimes(path, mtime, mtime)
}

// TestAuthHoldSurvivesUnexpiredButRejectedToken is the issue #794 regression
// test. A token revoked server-side keeps its future expiresAt on disk, so the
// old rule ("release the hold once the credentials file reports an unexpired
// token") cleared the hold on the very next tick — the loop redispatched, hit
// the same 401, and posted another park comment, roughly one every 19s. The
// hold must persist while the token on disk is unchanged, and release only once
// it is actually replaced.
//
// Correction (#801): the failures that originally motivated #794 were NOT a
// rejected token. They were acpx queue-owner startup failures misread as auth
// errors by the loop's regex classifier, and the agent was crashing inside acpx
// before it ever authenticated. The sticky hold keyed on the credentials
// fingerprint remains the right rule for genuine 401s; only the classification
// of the startup failure was wrong.
func TestAuthHoldSurvivesUnexpiredButRejectedToken(t *testing.T) {
	origHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", origHome) }()
	home := t.TempDir()
	_ = os.Setenv("HOME", home)

	f := newFake()
	r := newRunner(t, f, "")

	// The token that agent runs are failing against: unexpired on disk, but
	// rejected by the API.
	writeCreds(t, home, "revoked-token", now().Add(4*time.Hour))

	if err := r.setAuthCooldown(now().Add(30*time.Minute), "", agent.ClaudeCredentialModeOAuth); err != nil {
		t.Fatal(err)
	}
	until, err := r.getCooldown()
	if err != nil {
		t.Fatalf("getCooldown: %v", err)
	}
	if until.IsZero() {
		t.Fatal("auth hold must persist while the rejected token is still on disk — " +
			"an unexpired expiresAt does not mean the token works (#794)")
	}

	// A real reconnect replaces the token. Only now may the hold release.
	writeCreds(t, home, "fresh-token", now().Add(4*time.Hour))
	until, err = r.getCooldown()
	if err != nil {
		t.Fatalf("getCooldown after reconnect: %v", err)
	}
	if !until.IsZero() {
		t.Error("auth hold must release once the credentials have actually been replaced")
	}
}

// TestAuthHoldPostsOneCommentPerEvent guards the other half of #794: the park
// note posted to the issue is an escalation, not a progress log, so re-entering
// the hold after a restart — or from multiple failing runs in the same episode
// — buried the issue under a comment every ~19s.
func TestAuthHoldPostsOneCommentPerEvent(t *testing.T) {
	origHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", origHome) }()
	home := t.TempDir()
	_ = os.Setenv("HOME", home)
	writeCreds(t, home, "revoked-token", now().Add(4*time.Hour))

	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")

	authRun := func() {
		t.Helper()
		if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
			t.Fatal(err)
		}
		runDir, err := r.store(1).CreateRun(now())
		if err != nil {
			t.Fatal(err)
		}
		out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Internal error: Failed to authenticate. API Error: 401 Invalid authentication credentials"}}` + "\n"
		if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := r.Run(context.Background()); err != nil {
			t.Fatalf("Run: %v", err)
		}
	}

	authRun()
	authRun()

	if got := len(f.comments[1]); got != 1 {
		t.Errorf("auth hold posted %d comments, want exactly 1 per hold event; got %v", got, f.comments[1])
	}
}

// TestAuthHoldStaysQuietAcrossBackstopRetries is the issue #799 regression
// test. TestAuthHoldPostsOneCommentPerEvent above only exercises retries inside
// one backstop window, which is not how the loop actually behaves over hours:
// the backstop elapses on purpose (so a transient failure is eventually
// retried), the loop redispatches into the same broken credentials, and parks
// again. Keying the park comment on the cooldown's until-timestamp made every
// one of those retries look like a fresh event — issue #799 collected an
// identical "needs re-authentication" comment every ~35 minutes for 13 hours.
//
// The auth event is identified by the credentials that are failing, so as long
// as nobody reconnects, there is exactly one comment and one supervisor
// notification, however many backstop windows come and go.
func TestAuthHoldStaysQuietAcrossBackstopRetries(t *testing.T) {
	origHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", origHome) }()
	home := t.TempDir()
	_ = os.Setenv("HOME", home)
	writeCreds(t, home, "revoked-token", now().Add(400*time.Hour))

	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	n := &recordedNotifier{}
	r.Notifier = n
	clk := setStuckNow(r, now())

	// One park: the backstop has elapsed, so the loop redispatched the issue
	// (in-process) and the run failed against the same rejected token again.
	authRun := func() {
		t.Helper()
		if err := f.SetLabels(context.Background(), 1, []string{"loop/plan-in-process"}); err != nil {
			t.Fatal(err)
		}
		if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
			t.Fatal(err)
		}
		runDir, err := r.store(1).CreateRun(r.now())
		if err != nil {
			t.Fatal(err)
		}
		out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Internal error: Failed to authenticate. API Error: 401 Invalid authentication credentials"}}` + "\n"
		if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := r.Run(context.Background()); err != nil {
			t.Fatalf("Run: %v", err)
		}
	}

	// Six parks spread over ~3.5h: each one lands after the previous hold's
	// backstop has elapsed, which is exactly the cadence from #799.
	for range 6 {
		authRun()
		*clk = clk.Add(authHoldBackstop + 5*time.Minute)
	}

	if got := len(f.comments[1]); got != 1 {
		t.Errorf("auth hold posted %d comments across backstop retries, want exactly 1 per auth event (#799); got %v",
			got, f.comments[1])
	}
	if got := len(n.snapshot()); got != 1 {
		t.Errorf("auth hold sent %d supervisor notifications, want exactly 1 per auth event", got)
	}

	// A reconnect that does not fix things (a fresh token that is itself
	// rejected) is a new auth event and must be reported: it is new information
	// for the operator who just reconnected.
	writeCreds(t, home, "still-bad-token", clk.Add(400*time.Hour))
	authRun()

	if got := len(f.comments[1]); got != 2 {
		t.Errorf("a failure against replaced credentials is a new auth event and must be reported: got %d comments, want 2; %v",
			got, f.comments[1])
	}
}

// TestAuthCooldownReleasedOnValidCredentials covers the resume-on-reconnect
// path: once .credentials.json reports a token whose expiresAt is in the
// future, getCooldown must return zero (loop free to dispatch) and the on-
// disk cooldown must be cleared, so the next tick resumes without waiting
// for the backstop to elapse (issue #733 acceptance criterion 2).
func TestAuthCooldownReleasedOnValidCredentials(t *testing.T) {
	origHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", origHome) }()

	tmp, err := os.MkdirTemp("", "agentloop-authcooldown-home")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	_ = os.Setenv("HOME", tmp)

	f := newFake()
	r := newRunner(t, f, "")

	if err := r.setAuthCooldown(now().Add(30*time.Minute), "", agent.ClaudeCredentialModeOAuth); err != nil {
		t.Fatal(err)
	}
	// With no credentials file yet, the cooldown is in effect.
	until, err := r.getCooldown()
	if err != nil {
		t.Fatalf("getCooldown: %v", err)
	}
	if until.IsZero() {
		t.Fatal("cooldown must be in effect when credentials are still bad")
	}

	// Simulate a successful Web UI reconnect: .credentials.json now reports
	// a valid token whose expiresAt is well after now.
	if err := os.MkdirAll(filepath.Join(tmp, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	future := now().Add(4 * time.Hour).UnixMilli()
	creds := `{"claudeAiOauth":{"expiresAt":` + strconv.FormatInt(future, 10) + `}}`
	if err := os.WriteFile(filepath.Join(tmp, ".claude", ".credentials.json"), []byte(creds), 0o644); err != nil {
		t.Fatal(err)
	}
	until, err = r.getCooldown()
	if err != nil {
		t.Fatalf("getCooldown after refresh: %v", err)
	}
	if !until.IsZero() {
		t.Errorf("cooldown must be cleared once credentials are valid, got %v", until)
	}
	if _, err := os.Stat(r.cooldownPath()); !os.IsNotExist(err) {
		t.Errorf("cooldown file must be removed after auto-release, stat err = %v", err)
	}
}

// TestStartCooldownSkipStableAcrossTicks is the #916 companion to
// TestStartCooldownSkipSurfacesInBody: five successive ticks while the loop is
// parked in the same rate-limit cooldown must add zero comments. Was
// TestStartCooldownSkipNoCommentForOriginator before #916 — the old test
// relied on the cooldownNotifiedUntilKey dedup, which the fix removed entirely.
func TestStartCooldownSkipStableAcrossTicks(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	r := newRunner(t, f, "")

	if err := r.setCooldown(now().Add(2 * time.Hour)); err != nil {
		t.Fatal(err)
	}

	for i := range 5 {
		if err := r.Run(context.Background()); err != nil {
			t.Fatalf("Run #%d: %v", i, err)
		}
		if len(f.comments[1]) != 0 {
			t.Fatalf("cooldown pause must not create comments across ticks; tick %d has %v", i, f.comments[1])
		}
	}
}

// TestAuthHoldSkippedWhenCredentialsReplacedMidRun covers the issue #1162 scenario:
// a run dispatched under token A fails with an auth error, but an operator reconnected
// (updating .credentials.json) while the run was in flight. The loop must skip arming
// the fleet-wide auth hold and allow immediate redispatch.
func TestAuthHoldSkippedWhenCredentialsReplacedMidRun(t *testing.T) {
	origHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", origHome) }()
	tmp := t.TempDir()
	_ = os.Setenv("HOME", tmp)

	claudeDir := filepath.Join(tmp, ".claude")
	if err := os.MkdirAll(claudeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	credFile := filepath.Join(claudeDir, ".credentials.json")

	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	bin := stub(t, `
cat <<'EOF'
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"usage_update","used":100,"size":200000,"_meta":{"usage":{"inputTokens":1000,"outputTokens":50}}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"<!-- loop-plan -->\nplan\n<!-- /loop-plan -->"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
EOF
`)
	r := newRunner(t, f, bin)

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runStart := now().Add(-5 * time.Minute)
	runDir, err := r.store(1).CreateRun(runStart)
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Internal error: Failed to authenticate: OAuth session expired and could not be refreshed"}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	// Write new credentials with mtime AFTER runStart (simulating operator reconnect mid-run)
	newCreds := `{"claudeAiOauth":{"accessToken":"fresh-token-after-reconnect","expiresAt":` + strconv.FormatInt(now().Add(4*time.Hour).UnixMilli(), 10) + `}}`
	if err := os.WriteFile(credFile, []byte(newCreds), 0o644); err != nil {
		t.Fatal(err)
	}
	newMtime := runStart.Add(2 * time.Minute)
	if err := os.Chtimes(credFile, newMtime, newMtime); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// No cooldown should be armed
	cd, err := r.readCooldown()
	if err != nil {
		t.Fatalf("readCooldown: %v", err)
	}
	if cd.Reason == cooldownReasonAuth || !cd.Until.IsZero() {
		t.Errorf("cooldown must NOT be armed when credentials were replaced mid-run, got %+v", cd)
	}

	// Issue must be in progress or completed, with no supervisor label or park comments
	labels := labelsOf(f, 1)
	if contains(labels, SupervisorLabel) {
		t.Errorf("issue must not have supervisor label, got %v", labels)
	}
	for _, c := range f.comments[1] {
		if strings.Contains(strings.ToLower(c), "re-authentication") {
			t.Errorf("no re-auth park comment should be posted when reconnect already occurred, got %q", c)
		}
	}
}

// TestAuthHoldArmedWhenCredentialsUnchanged asserts that when credentials have NOT
// been updated since the run was dispatched, the auth hold is armed normally.
func TestAuthHoldArmedWhenCredentialsUnchanged(t *testing.T) {
	origHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", origHome) }()
	tmp := t.TempDir()
	_ = os.Setenv("HOME", tmp)

	claudeDir := filepath.Join(tmp, ".claude")
	if err := os.MkdirAll(claudeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	credFile := filepath.Join(claudeDir, ".credentials.json")

	// Write old credentials with mtime BEFORE runStart
	oldCreds := `{"claudeAiOauth":{"accessToken":"old-bad-token","expiresAt":` + strconv.FormatInt(now().Add(-1*time.Hour).UnixMilli(), 10) + `}}`
	if err := os.WriteFile(credFile, []byte(oldCreds), 0o644); err != nil {
		t.Fatal(err)
	}
	runStart := now().Add(-5 * time.Minute)
	oldMtime := runStart.Add(-10 * time.Minute)
	if err := os.Chtimes(credFile, oldMtime, oldMtime); err != nil {
		t.Fatal(err)
	}

	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(runStart)
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Internal error: Failed to authenticate: OAuth session expired and could not be refreshed"}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Cooldown must be armed with reason "auth"
	cd, err := r.readCooldown()
	if err != nil {
		t.Fatalf("readCooldown: %v", err)
	}
	if cd.Reason != cooldownReasonAuth {
		t.Errorf("cooldown reason = %q, want %q", cd.Reason, cooldownReasonAuth)
	}
	if cd.Creds == "" {
		t.Error("cooldown must record credentials fingerprint")
	}
}

// TestAuthHoldArmedWhenExpiredCredentialsRewrittenMidRun is the issue #1281
// regression: the worker rewrites .credentials.json at run end (saveCredential),
// so an auth-failed run leaves the credential file with an mtime AFTER runStart
// even though the token on disk is the same expired, unrefreshable one. The
// mtime-only guard (#1162) mistook that for an operator reconnect and skipped
// arming the hold, so the fleet kept burning failing runs. With the token
// expired, the hold must arm.
func TestAuthHoldArmedWhenExpiredCredentialsRewrittenMidRun(t *testing.T) {
	origHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", origHome) }()
	tmp := t.TempDir()
	_ = os.Setenv("HOME", tmp)

	claudeDir := filepath.Join(tmp, ".claude")
	if err := os.MkdirAll(claudeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	credFile := filepath.Join(claudeDir, ".credentials.json")

	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runStart := now().Add(-5 * time.Minute)
	runDir, err := r.store(1).CreateRun(runStart)
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Internal error: Failed to authenticate: OAuth session expired and could not be refreshed"}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	// The worker's post-run save-back rewrites the credential (mtime AFTER
	// runStart), but the token is the same EXPIRED one — expiresAt in the past.
	expiredCreds := `{"claudeAiOauth":{"accessToken":"expired-token-rewritten-by-worker","expiresAt":` + strconv.FormatInt(now().Add(-1*time.Hour).UnixMilli(), 10) + `}}`
	if err := os.WriteFile(credFile, []byte(expiredCreds), 0o644); err != nil {
		t.Fatal(err)
	}
	newMtime := runStart.Add(2 * time.Minute)
	if err := os.Chtimes(credFile, newMtime, newMtime); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	cd, err := r.readCooldown()
	if err != nil {
		t.Fatalf("readCooldown: %v", err)
	}
	if cd.Reason != cooldownReasonAuth {
		t.Errorf("cooldown reason = %q, want %q — an expired credential rewritten mid-run must still arm the auth hold", cd.Reason, cooldownReasonAuth)
	}
}

// TestCooldownSkipReasonNamesCause pins that the skip reason spells out the
// cause + remediation, so a fleet cooldown is diagnosable from the skip log
// itself rather than requiring a hunt through run outcomes. The auth case is
// the one that silently wedged the fleet (expired Claude token).
func TestCooldownSkipReasonNamesCause(t *testing.T) {
	until := time.Date(2026, 9, 12, 6, 0, 0, 0, time.UTC)

	auth := cooldownSkipReason(cooldownFile{
		Until:  until,
		Reason: cooldownReasonAuth,
		Detail: "the token expired at 2026-09-11T17:15:18Z",
	})
	for _, want := range []string{"auth hold", "the token expired at 2026-09-11T17:15:18Z", "Reconnect Claude", "claude auth login --claudeai"} {
		if !strings.Contains(auth, want) {
			t.Errorf("auth reason missing %q: %s", want, auth)
		}
	}
	// Auth hold with no recorded detail still explains itself.
	if got := cooldownSkipReason(cooldownFile{Until: until, Reason: cooldownReasonAuth}); !strings.Contains(got, "signed out") {
		t.Errorf("auth reason without detail should still explain the cause: %s", got)
	}

	quota := cooldownSkipReason(cooldownFile{
		Until:   until,
		Scope:   agent.RateLimitScopeWeekly,
		Message: "You've hit your weekly limit · resets Sep 14",
	})
	for _, want := range []string{"quota", agent.RateLimitScopeWeekly, "weekly limit"} {
		if !strings.Contains(quota, want) {
			t.Errorf("quota reason missing %q: %s", want, quota)
		}
	}

	// A plain (unclassified) cooldown keeps the original terse form.
	if got := cooldownSkipReason(cooldownFile{Until: until}); got != "loop is in cooldown until "+until.Format(time.RFC3339) {
		t.Errorf("plain reason = %q", got)
	}
}

// TestEligibleFlagsLoopLevelCooldown: a fleet cooldown makes eligible return
// loopLevel=true with the cause-naming reason, so start() logs it once per tick
// instead of once per skipped issue. A per-issue skip (excluded label) is not
// loop-level.
func TestEligibleFlagsLoopLevelCooldown(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	r := newRunner(t, f, "")
	// A rate-limit cooldown is not auto-released by the auth-hold logic, so it
	// stays active for the check (unlike an auth hold, which needs creds state).
	until := r.now().Add(30 * time.Minute)
	if err := r.setRateLimitCooldown(until, agent.RateLimitScopeWeekly, "weekly limit hit"); err != nil {
		t.Fatal(err)
	}
	ok, reason, loopLevel, err := r.eligible(*f.issues[1])
	if err != nil {
		t.Fatalf("eligible: %v", err)
	}
	if ok || !loopLevel {
		t.Fatalf("cooldown skip: ok=%v loopLevel=%v, want ok=false loopLevel=true", ok, loopLevel)
	}
	if !strings.Contains(reason, "quota") {
		t.Errorf("reason should name the quota cause: %s", reason)
	}

	// Clear the cooldown; an excluded-label skip is per-issue, not loop-level.
	if err := r.clearCooldown(); err != nil {
		t.Fatal(err)
	}
	r.Repo.Config.ExclusionLabels = []string{"blocked"}
	f.add(2, "guettli", "open", "loop/plan", "blocked")
	ok, _, loopLevel, err = r.eligible(*f.issues[2])
	if err != nil {
		t.Fatalf("eligible(2): %v", err)
	}
	if ok || loopLevel {
		t.Fatalf("excluded-label skip: ok=%v loopLevel=%v, want ok=false loopLevel=false", ok, loopLevel)
	}
}

// captureLoopLogs redirects slog to a buffer for the duration of fn and returns
// everything logged, so a test can assert on the loop's log lines.
func captureLoopLogs(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	fn()
	return buf.String()
}

// TestCooldownSkipLogsOncePerTick pins the dedupe: a fleet cooldown skips every
// input issue, but the cause is logged once per tick ("loop skipping all input
// issues"), not once per issue — while every issue is still counted skipped.
func TestCooldownSkipLogsOncePerTick(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	f.add(2, "guettli", "open", "loop/plan")
	f.add(3, "guettli", "open", "loop/plan")
	r := newRunner(t, f, "")
	if err := r.setRateLimitCooldown(r.now().Add(30*time.Minute), agent.RateLimitScopeWeekly, "weekly limit hit"); err != nil {
		t.Fatal(err)
	}

	logs := captureLoopLogs(t, func() {
		if err := r.Run(context.Background()); err != nil {
			t.Fatalf("Run: %v", err)
		}
	})

	if n := strings.Count(logs, "loop skipping all input issues"); n != 1 {
		t.Errorf("loop-global cooldown skip logged %d times, want exactly 1", n)
	}
	if n := strings.Count(logs, `"issue skipped"`); n != 0 {
		t.Errorf("per-issue skip lines = %d, want 0 (cooldown is loop-global, deduped)", n)
	}
	// The count is not deduped — every skipped issue is still tallied.
	if !strings.Contains(logs, `"skipped":3`) {
		t.Errorf("tick summary should report skipped:3; logs:\n%s", logs)
	}
	// The one line names the cause so it is actionable on its own.
	if !strings.Contains(logs, "Anthropic-quota cooldown") {
		t.Errorf("the skip line should name the cause")
	}
}

// TestAuthHoldLogsFleetLineOnce: arming a fleet auth hold emits exactly one loud
// fleet-level line naming the remediation — the single signal an operator needs,
// independent of any Notifier. Mirrors TestAuthHoldParksLoop's arming setup.
func TestAuthHoldLogsFleetLineOnce(t *testing.T) {
	origHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", origHome) }()
	_ = os.Setenv("HOME", t.TempDir())

	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Internal error: Failed to authenticate. API Error: 401 Invalid authentication credentials"}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	logs := captureLoopLogs(t, func() {
		if err := r.Run(context.Background()); err != nil {
			t.Fatalf("Run: %v", err)
		}
	})

	if n := strings.Count(logs, "FLEET AUTH HOLD ARMED"); n != 1 {
		t.Fatalf("FLEET AUTH HOLD ARMED logged %d times, want exactly 1; logs:\n%s", n, logs)
	}
	if !strings.Contains(logs, "claude auth login --claudeai") {
		t.Errorf("the fleet arm line should carry the reconnect remediation")
	}
}
