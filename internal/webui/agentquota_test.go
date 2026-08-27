package webui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestAgentQuotaStatusEmpty covers the daemon at rest: no loop has a cooldown
// file, so the endpoint reports Active=false with no loops. The SPA banner
// hides in this state.
func TestAgentQuotaStatusEmpty(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s := newSummaryTestServer(t, now)

	w := authedAPI(t, s, "GET", "/api/v1/agent-quota", "")
	if w.Code != 200 {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var st agentQuotaStatus
	decode(t, w, &st)
	if st.Active {
		t.Errorf("Active = true with no cooldowns; got %+v", st)
	}
	if len(st.Loops) != 0 {
		t.Errorf("Loops = %v, want empty", st.Loops)
	}
	if st.SoonestLimitedUntil != "" {
		t.Errorf("SoonestLimitedUntil = %q, want empty", st.SoonestLimitedUntil)
	}
}

// TestAgentQuotaStatusHeld is the issue #909 happy path: a loop parked on an
// Anthropic-quota cooldown must set Active and carry the resume time so the
// SPA can render its countdown banner without inspecting the tick engine.
func TestAgentQuotaStatusHeld(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s := newSummaryTestServer(t, now)

	until := now.Add(25 * time.Minute)
	writeQuotaCooldown(t, s.cfg.Data.DataDir, "demo", until)

	w := authedAPI(t, s, "GET", "/api/v1/agent-quota", "")
	if w.Code != 200 {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var st agentQuotaStatus
	decode(t, w, &st)
	if !st.Active {
		t.Fatalf("Active = false with a live cooldown; got %+v", st)
	}
	if len(st.Loops) != 1 || st.Loops[0].Name != "demo" {
		t.Fatalf("Loops = %+v, want [{demo …}]", st.Loops)
	}
	want := until.UTC().Format(time.RFC3339)
	if st.Loops[0].LimitedUntil != want {
		t.Errorf("Loops[0].LimitedUntil = %q, want %q", st.Loops[0].LimitedUntil, want)
	}
	if st.SoonestLimitedUntil != want {
		t.Errorf("SoonestLimitedUntil = %q, want %q", st.SoonestLimitedUntil, want)
	}
}

// TestAgentQuotaStatusIgnoresAuthHold is the mirror check: an auth-hold
// cooldown must NOT surface on this endpoint (it has its own banner via
// /api/v1/claude-auth). Confusing the two would tell operators to reset the
// Anthropic quota when the actual problem is a bad token.
func TestAgentQuotaStatusIgnoresAuthHold(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s := newSummaryTestServer(t, now)

	writeAuthCooldown(t, s.cfg.Data.DataDir, "demo", now.Add(2*time.Hour), "deadbeef", "")

	w := authedAPI(t, s, "GET", "/api/v1/agent-quota", "")
	if w.Code != 200 {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var st agentQuotaStatus
	decode(t, w, &st)
	if st.Active {
		t.Errorf("Active = true on an auth-hold cooldown; got %+v", st)
	}
}

// TestAgentQuotaStatusIgnoresExpired: a cooldown whose Until is already in the
// past must not surface — the loop is free to dispatch again, the banner is
// stale. The Web UI must clear immediately when the daemon considers the
// cooldown lapsed rather than lingering until an operator refreshes.
func TestAgentQuotaStatusIgnoresExpired(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s := newSummaryTestServer(t, now)

	writeQuotaCooldown(t, s.cfg.Data.DataDir, "demo", now.Add(-time.Minute))

	w := authedAPI(t, s, "GET", "/api/v1/agent-quota", "")
	if w.Code != 200 {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var st agentQuotaStatus
	decode(t, w, &st)
	if st.Active {
		t.Errorf("Active = true on an already-lapsed cooldown; got %+v", st)
	}
}

// TestAgentQuotaStatusMultipleLoopsSoonestFirst covers a fleet with more than
// one parked loop: SoonestLimitedUntil must be the earliest resume, and the
// loops list must be ordered so the banner's leading entry is the countdown
// operators are actually waiting on.
func TestAgentQuotaStatusMultipleLoopsSoonestFirst(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	loopDir := t.TempDir()
	writeMinimalLoop(t, loopDir, "alpha")
	writeMinimalLoop(t, loopDir, "beta")
	s := newSummaryTestServerFromLoopDir(t, loopDir, now)

	alphaUntil := now.Add(45 * time.Minute)
	betaUntil := now.Add(10 * time.Minute)
	writeQuotaCooldown(t, s.cfg.Data.DataDir, "alpha", alphaUntil)
	writeQuotaCooldown(t, s.cfg.Data.DataDir, "beta", betaUntil)

	w := authedAPI(t, s, "GET", "/api/v1/agent-quota", "")
	if w.Code != 200 {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var st agentQuotaStatus
	decode(t, w, &st)
	if !st.Active || len(st.Loops) != 2 {
		t.Fatalf("Active/Loops = %v/%+v, want Active=true and 2 loops", st.Active, st.Loops)
	}
	if st.Loops[0].Name != "beta" {
		t.Errorf("Loops[0].Name = %q, want beta (soonest resume first)", st.Loops[0].Name)
	}
	if st.SoonestLimitedUntil != betaUntil.UTC().Format(time.RFC3339) {
		t.Errorf("SoonestLimitedUntil = %q, want %q", st.SoonestLimitedUntil, betaUntil.UTC().Format(time.RFC3339))
	}
}

// TestAgentQuotaStatusRequiresAuth guards the endpoint against anonymous
// polls: the daemon-wide cooldown snapshot is not something a random caller
// should be able to enumerate.
func TestAgentQuotaStatusRequiresAuth(t *testing.T) {
	s := newSummaryTestServer(t, time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/agent-quota", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated call returned %d, want 401", w.Code)
	}
}

// TestAgentQuotaStatusWeeklyScopeAndMessage covers issue #1145: a weekly-limit
// cooldown must surface its scope and original message so the banner can render
// a distinct heading and echo Claude's text verbatim. The soonest-resuming
// loop drives the top-level scope/message.
func TestAgentQuotaStatusWeeklyScopeAndMessage(t *testing.T) {
	now := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	s := newSummaryTestServer(t, now)

	until := now.Add(3 * 24 * time.Hour)
	msg := "You've hit your weekly limit · resets Aug 27, 3pm (Europe/Berlin)"
	writeQuotaCooldownFull(t, s.cfg.Data.DataDir, "demo", until, "weekly", msg)

	w := authedAPI(t, s, "GET", "/api/v1/agent-quota", "")
	if w.Code != 200 {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var st agentQuotaStatus
	decode(t, w, &st)
	if !st.Active {
		t.Fatalf("Active = false with a live cooldown; got %+v", st)
	}
	if st.Scope != "weekly" {
		t.Errorf("Scope = %q, want weekly", st.Scope)
	}
	if st.Message != msg {
		t.Errorf("Message = %q, want %q", st.Message, msg)
	}
	if len(st.Loops) != 1 || st.Loops[0].Scope != "weekly" || st.Loops[0].Message != msg {
		t.Errorf("Loops = %+v, want one weekly loop carrying the message", st.Loops)
	}
}

// writeQuotaCooldownFull writes a rate-limit cooldown.json carrying a scope and
// original message, the shape setRateLimitCooldown persists for a weekly / hourly
// quota park (issue #1145).
func writeQuotaCooldownFull(t *testing.T, dataDir, loopName string, until time.Time, scope, message string) {
	t.Helper()
	dir := filepath.Join(dataDir, loopName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(struct {
		Until   time.Time `json:"until"`
		Scope   string    `json:"scope,omitempty"`
		Message string    `json:"message,omitempty"`
	}{Until: until, Scope: scope, Message: message})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cooldown.json"), body, 0o644); err != nil {
		t.Fatalf("write cooldown: %v", err)
	}
}

// writeQuotaCooldown writes a cooldown.json with no reason set, the shape the
// loop runner persists when it parks on an Anthropic-quota rate-limit
// (setCooldown in internal/loop). Mirrors writeAuthCooldown so both cooldown
// flavours are exercised via the same fixture pattern.
func writeQuotaCooldown(t *testing.T, dataDir, loopName string, until time.Time) {
	t.Helper()
	dir := filepath.Join(dataDir, loopName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(struct {
		Until time.Time `json:"until"`
	}{Until: until})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cooldown.json"), body, 0o644); err != nil {
		t.Fatalf("write cooldown: %v", err)
	}
}
