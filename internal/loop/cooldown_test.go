package loop

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/lock"
)

// TestRateLimitWait covers the rate-limit classifier used in finishOne. It
// must fire on both signals: an explicit error.data.errorKind == "rate_limit"
// (newer acpx), and the message text alone (older acpx / bare-API errors
// where errorKind is unset — the case from issue #126 that was escalating
// runs to NeedSupervisor instead of waiting).
func TestRateLimitWait(t *testing.T) {
	now := time.Date(2026, 6, 7, 5, 0, 0, 0, time.UTC)

	t.Run("message text alone (errorKind empty) is capped at 30m", func(t *testing.T) {
		res := agent.Result{ErrorMessage: "Internal error: You've hit your limit · resets 9am (UTC)"}
		got, ok := rateLimitWait(res, now)
		if !ok {
			t.Fatal("ok = false, want true (message text alone must trigger detection)")
		}
		want := now.Add(30 * time.Minute)
		if !got.Equal(want) {
			t.Errorf("until = %v, want %v", got, want)
		}
	})

	t.Run("errorKind without parseable text falls back to 30 minutes", func(t *testing.T) {
		res := agent.Result{ErrorKind: "rate_limit", ErrorMessage: "Internal error"}
		got, ok := rateLimitWait(res, now)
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
		if _, ok := rateLimitWait(res, now); ok {
			t.Error("ok = true on unrelated failure, want false")
		}
	})

	t.Run("explicit kind plus parseable text is capped at 30m", func(t *testing.T) {
		res := agent.Result{
			ErrorKind:    "rate_limit",
			ErrorMessage: "Internal error: You've hit your limit · resets 9:30pm (UTC)",
		}
		got, ok := rateLimitWait(res, now)
		if !ok {
			t.Fatal("ok = false")
		}
		want := now.Add(30 * time.Minute)
		if !got.Equal(want) {
			t.Errorf("until = %v, want %v", got, want)
		}
	})

	t.Run("parsed reset time less than 30 minutes is preserved", func(t *testing.T) {
		res := agent.Result{ErrorMessage: "Internal error: You've hit your limit · resets 5:15am (UTC)"}
		got, ok := rateLimitWait(res, now)
		if !ok {
			t.Fatal("ok = false")
		}
		want := time.Date(2026, 6, 7, 5, 15, 0, 0, time.UTC)
		if !got.Equal(want) {
			t.Errorf("until = %v, want %v", got, want)
		}
	})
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

// TestStartCommentsOnCooldownSkip is the issue #469 regression test: an input
// issue blocked by the loop-wide cooldown receives a one-time comment naming
// the rate-limit pause and when the loop will resume, so its owner is not
// left wondering why nothing is happening. The comment is idempotent per
// cooldown event — repeated ticks during the same cooldown do not spam the
// issue.
func TestStartCommentsOnCooldownSkip(t *testing.T) {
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
	if len(f.comments[1]) != 1 {
		t.Fatalf("expected one cooldown comment, got %v", f.comments[1])
	}
	c := f.comments[1][0]
	if !strings.Contains(c, "rate limit") {
		t.Errorf("comment does not name the rate limit: %q", c)
	}
	if !strings.Contains(c, until.Format(time.RFC3339)) {
		t.Errorf("comment does not name the resume time %s: %q", until.Format(time.RFC3339), c)
	}

	// A second tick in the same cooldown must not add another comment.
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run #2: %v", err)
	}
	if len(f.comments[1]) != 1 {
		t.Fatalf("expected exactly one cooldown comment after two ticks, got %v", f.comments[1])
	}

	// A fresh cooldown event with a different until-time must trigger a new
	// comment — the resume time has changed and the owner needs to know.
	fresh := until.Add(time.Hour)
	if err := r.setCooldown(fresh); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run #3: %v", err)
	}
	if len(f.comments[1]) != 2 {
		t.Fatalf("expected a second comment for the fresh cooldown event, got %v", f.comments[1])
	}
	if !strings.Contains(f.comments[1][1], fresh.Format(time.RFC3339)) {
		t.Errorf("fresh-cooldown comment does not name the new resume time: %q", f.comments[1][1])
	}
}

// TestRateLimitCommentOmitsAccountEmail is the issue #574 regression test:
// when ParseResult tags a rate_limit ErrorMessage with the operator's Claude
// account email (" (account: <email>)"), finishOne must strip that suffix
// before posting the cooldown comment and link to the AgentLoop UI for the
// operator-visible details instead — the account email is internal and must
// not leak into the public issue comment.
func TestRateLimitCommentOmitsAccountEmail(t *testing.T) {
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
	// errorKind=rate_limit triggers ParseResult's account-suffix injection.
	out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Internal error: You're out of extra usage · resets 1pm (UTC)","data":{"errorKind":"rate_limit"}}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.comments[1]) != 1 {
		t.Fatalf("expected one cooldown comment, got %v", f.comments[1])
	}
	c := f.comments[1][0]
	if strings.Contains(c, email) {
		t.Errorf("cooldown comment must not contain the account email: %q", c)
	}
	if strings.Contains(c, "account:") {
		t.Errorf("cooldown comment must not contain the \"account:\" suffix: %q", c)
	}
	wantLink := "https://agentloop.thomas-guettler.de/issues/r/1"
	if !strings.Contains(c, wantLink) {
		t.Errorf("cooldown comment must link to the AgentLoop UI (%s): %q", wantLink, c)
	}
	if !strings.Contains(c, "AgentLoop UI") {
		t.Errorf("cooldown comment must name the AgentLoop UI: %q", c)
	}
}

// TestAuthHoldParksLoop is the issue #733 regression test: a Claude 401 /
// "needs reconnect" failure must park the loop in cooldown, return the
// issue to its InputLabel and post a single "reauth needed" comment — not
// escalate the issue to NeedSupervisor and burn a restart-budget slot the
// way a genuine failure would.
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

// TestAuthHoldFromStderrOnlyReconnect is the issue #787 regression test. When
// acpx fails to start the session, the result carries only a generic startup
// wrapper ("Session queue owner failed to start for session <uuid>") and the
// re-auth signature ("agent needs reconnect") reaches nothing but the agent's
// stderr. That message matches neither the auth nor the transient pattern, so
// the run used to escalate to NeedSupervisor instead of parking the fleet.
// The classifier must read the stderr tail and park in an auth cooldown.
func TestAuthHoldFromStderrOnlyReconnect(t *testing.T) {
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
	out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Session queue owner failed to start for session b3b30f91-7cb3-4133-be3e-c2e4269addcd"}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	stderr := "[acpx] starting session\n" +
		"[acpx] session agentloop-agentloop-issue-787 (b3b30f91-7cb3-4133-be3e-c2e4269addcd) · /data/agentloop/agentloop/issues/787 · agent needs reconnect\n"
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
	if cd.Reason != cooldownReasonAuth {
		t.Errorf("cooldown reason = %q, want %q", cd.Reason, cooldownReasonAuth)
	}

	labels := labelsOf(f, 1)
	if !contains(labels, "loop/plan") {
		t.Errorf("issue must be returned to InputLabel, got %v", labels)
	}
	if contains(labels, SupervisorLabel) {
		t.Errorf("issue must NOT carry %s when stderr reports a re-auth, got %v", SupervisorLabel, labels)
	}

	if len(f.comments[1]) != 1 {
		t.Fatalf("expected one park comment, got %v", f.comments[1])
	}
	c := f.comments[1][0]
	if !strings.Contains(strings.ToLower(c), "re-authentication") {
		t.Errorf("park comment must name the re-auth condition: %q", c)
	}
	// The comment must quote the stderr line that actually identified the
	// failure, not just the opaque startup wrapper the operator saw on #787.
	if !strings.Contains(c, "agent needs reconnect") {
		t.Errorf("park comment must quote the matching stderr line: %q", c)
	}
}

// TestAuthHoldDoesNotBurnRestartBudget verifies that a second auth failure
// does not escalate: the restart budget stays untouched (finishOne short
// circuits to handleAuthHold before maybeRestart can fire) and the loop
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
	out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"agent needs reconnect"}}` + "\n"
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
	if err := os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), []byte(creds), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestAuthHoldSurvivesUnexpiredButRejectedToken is the issue #794 regression
// test. A revoked token keeps its future expiresAt on disk, so the old rule
// ("release the hold once the credentials file reports an unexpired token")
// cleared the hold on the very next tick — the loop redispatched, acpx failed
// with "agent needs reconnect" again, and another park comment was posted,
// roughly one every 19s. The hold must persist while the token on disk is
// unchanged, and release only once it is actually replaced.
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

	if err := r.setAuthCooldown(now().Add(30 * time.Minute)); err != nil {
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
// comment is idempotent per issue per hold. It used to be posted on every
// entry into handleAuthHold, which — with a hold that cleared itself each tick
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
		out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"agent needs reconnect"}}` + "\n"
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

	if err := r.setAuthCooldown(now().Add(30 * time.Minute)); err != nil {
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

// TestStartCooldownSkipNoCommentForOriginator is the other half of the issue
// #469 invariant: the issue whose own run hit the Anthropic quota already
// received the explanatory comment in finishOne, so start() must not post a
// duplicate cooldown comment on subsequent ticks while the cooldown is still
// in effect. finishOne records the issue as already-notified by writing the
// idempotency key; this test exercises that contract directly.
func TestStartCooldownSkipNoCommentForOriginator(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	r := newRunner(t, f, "")

	until := now().Add(2 * time.Hour)
	if err := r.setCooldown(until); err != nil {
		t.Fatal(err)
	}
	// Simulate finishOne having already commented on this issue and recorded
	// the notification key — no further comment expected from start().
	if err := r.store(1).Set(cooldownNotifiedUntilKey, until.UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.comments[1]) != 0 {
		t.Fatalf("expected no cooldown comment when the issue was pre-notified, got %v", f.comments[1])
	}
}
