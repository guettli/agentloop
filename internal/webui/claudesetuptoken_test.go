package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// A token shaped exactly like what `claude setup-token` prints, so the shape
// validation is exercised rather than bypassed. It is a fabricated value — the
// regex only checks the prefix, the alphabet and the length.
const testSetupToken = "sk-ant-oat01-AAAABBBBCCCCDDDDEEEEFFFFGGGGHHHH_iiii-jjjj"

// newSetupTokenServer wires a Server whose claudeAuth points at a temp HOME and
// whose clock is pinned, with the experimental gate open. It returns the server
// and that HOME so a test can assert on the stored file directly.
func newSetupTokenServer(t *testing.T, now time.Time) (*Server, string) {
	t.Helper()
	s := newSummaryTestServer(t, now)
	home := t.TempDir()
	s.claudeAuth.home = home
	// Verification makes a real API request; the tests that care about it stub
	// it themselves (TestSetupTokenIsVerifiedBeforeItIsStored).
	s.claudeAuth.verifyToken = func(context.Context, string) error { return nil }
	t.Setenv(claudeSetupTokenGateEnvVar, claudeSetupTokenGateValue)
	return s, home
}

// writeCredsFile writes a subscription session file whose accessToken expires
// at expiresAt. It carries no refreshToken on purpose: that makes "past its
// expiry" unambiguously "a human must reconnect" (AuthCredentialsRefreshable is
// false), which is the lapsed state these tests put behind a setup-token.
func writeCredsFile(t *testing.T, home string, expiresAt time.Time) {
	t.Helper()
	dir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"session-access-token","expiresAt":%d,"scopes":["user:inference"],"subscriptionType":"max"}}`,
		expiresAt.UnixMilli())
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// postSetupToken pastes a token through the real HTTP surface.
func postSetupToken(t *testing.T, s *Server, token, expiresAt string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]string{"token": token, "expiresAt": expiresAt})
	if err != nil {
		t.Fatal(err)
	}
	return authedAPI(t, s, http.MethodPost, "/api/v1/claude-auth/setup-token", string(body))
}

// TestSetupTokenPasteRoundTrip is the paste path's happy case: a token the
// operator pasted must come back out of the store the agent reads, and the
// status must report setup-token mode with the operator-vouched expiry. The
// round trip through agent.ReadClaudeSetupToken is the point — anything less
// would prove only that the handler returned 200.
func TestSetupTokenPasteRoundTrip(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	s, home := newSetupTokenServer(t, now)

	w := postSetupToken(t, s, testSetupToken, "2027-09-15")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var st claudeAuthStatus
	decode(t, w, &st)
	if st.Mode != agent.ClaudeCredentialModeSetupToken {
		t.Errorf("Mode = %q, want %q", st.Mode, agent.ClaudeCredentialModeSetupToken)
	}
	if st.ExpiresAtSource != agent.ClaudeSetupTokenSourceOperator {
		t.Errorf("ExpiresAtSource = %q, want operator", st.ExpiresAtSource)
	}
	if !st.Connected || st.Expired {
		t.Errorf("Connected/Expired = %v/%v, want true/false", st.Connected, st.Expired)
	}
	if st.MintedAt != now.Format(time.RFC3339) {
		t.Errorf("MintedAt = %q, want %q", st.MintedAt, now.Format(time.RFC3339))
	}

	tok, ok := agent.ReadClaudeSetupToken(home)
	if !ok {
		t.Fatal("no token in the store the agent reads")
	}
	if tok.Token != testSetupToken {
		t.Errorf("stored token = %q, want the pasted one", tok.Token)
	}
	if want := time.Date(2027, 9, 15, 0, 0, 0, 0, time.UTC); !tok.ExpiresAt.Equal(want) {
		t.Errorf("ExpiresAt = %v, want %v", tok.ExpiresAt, want)
	}
}

// TestSetupTokenPasteBlankExpiryIsEstimated covers the Q4 fallback: when nobody
// recorded a real date the record carries the one-year estimate AND says so.
// The label is what keeps the UI from presenting a guess as a confirmed date —
// the one state in which a fleet gets no advance warning at all.
func TestSetupTokenPasteBlankExpiryIsEstimated(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	s, home := newSetupTokenServer(t, now)

	w := postSetupToken(t, s, testSetupToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var st claudeAuthStatus
	decode(t, w, &st)
	if st.ExpiresAtSource != agent.ClaudeSetupTokenSourceEstimated {
		t.Errorf("ExpiresAtSource = %q, want estimated", st.ExpiresAtSource)
	}
	tok, ok := agent.ReadClaudeSetupToken(home)
	if !ok {
		t.Fatal("no token stored")
	}
	if want := now.Add(365 * 24 * time.Hour); !tok.ExpiresAt.Equal(want) {
		t.Errorf("ExpiresAt = %v, want the estimated %v", tok.ExpiresAt, want)
	}
}

// TestSetupTokenPasteRejectsMalformed covers every paste that is not a token.
// Each must be rejected BEFORE anything is stored: a half-accepted paste would
// switch the whole fleet onto a credential that cannot authenticate, and the
// symptom would be every run failing at once.
//
// It also pins that no message echoes the input. A rejected paste is still a
// secret — most often the right token with one character wrong — and these
// messages reach the response body, the SPA and any proxy in front of it.
func TestSetupTokenPasteRejectsMalformed(t *testing.T) {
	cases := []struct {
		name  string
		token string
	}{
		{"empty", ""},
		{"the authorize URL instead of the token", "https://claude.com/cai/oauth/authorize?code=true&client_id=abc&state=st"},
		{"an api key", "sk-ant-api03-AAAABBBBCCCCDDDDEEEEFFFFGGGGHHHH_iiii-jjjj"},
		{"the refresh half of a session", "sk-ant-ort01-AAAABBBBCCCCDDDDEEEEFFFFGGGGHHHH_iiii-jjjj"},
		{"truncated after the prefix", "sk-ant-oat01-short"},
		{"two tokens pasted together", testSetupToken + " " + testSetupToken},
		{"a trailing shell prompt", testSetupToken + "\n$ "},
		{"illegal characters after the prefix", "sk-ant-oat01-AAAABBBB$$$$DDDDEEEEFFFFGGGGHHHH_iiii-jjjj"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
			s, home := newSetupTokenServer(t, now)

			w := postSetupToken(t, s, tc.token, "")
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400 — body=%s", w.Code, w.Body.String())
			}
			var e apiv1.Error
			decode(t, w, &e)
			if e.Error == "" {
				t.Error("no error message")
			}
			// Only meaningful for inputs long enough to be a credential; the
			// short ones cannot leak anything worth protecting.
			if len(tc.token) > 20 && strings.Contains(w.Body.String(), tc.token[:20]) {
				t.Errorf("the response echoed the pasted input: %s", w.Body.String())
			}
			if _, ok := agent.ReadClaudeSetupToken(home); ok {
				t.Error("a rejected paste was stored anyway")
			}
		})
	}
}

// TestSetupTokenPasteRejectsBadExpiry pins the strict parse. An unparseable or
// already-past date is an error, not a silent downgrade to the estimate: the
// whole value of an operator-supplied date is that someone vouched for it, so
// quietly replacing it while still labelling the record "operator" would make
// the UI claim a provenance the date does not have.
func TestSetupTokenPasteRejectsBadExpiry(t *testing.T) {
	for _, expiry := range []string{"not-a-date", "2020-01-01", "15/09/2027", "2026-10-02T11:00:00Z"} {
		t.Run(expiry, func(t *testing.T) {
			now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
			s, home := newSetupTokenServer(t, now)

			w := postSetupToken(t, s, testSetupToken, expiry)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400 — body=%s", w.Code, w.Body.String())
			}
			if _, ok := agent.ReadClaudeSetupToken(home); ok {
				t.Error("the token was stored despite an unusable expiry")
			}
		})
	}
}

// TestSetupTokenNeverReachesResponseOrLogs is the containment test. The token is
// worth a year of fleet access, so the only place it may ever appear is the 0600
// file: not the success response, not the error path, and not the logs, which
// ship to the observability stack.
func TestSetupTokenNeverReachesResponseOrLogs(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	s, _ := newSetupTokenServer(t, now)

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	okBody := postSetupToken(t, s, testSetupToken, "2027-09-15").Body.String()
	// The same token through the error path: a bad expiry means the handler
	// fails AFTER it has the token in hand.
	errBody := postSetupToken(t, s, testSetupToken, "not-a-date").Body.String()
	delBody := authedAPI(t, s, http.MethodDelete, "/api/v1/claude-auth/setup-token", "").Body.String()

	for name, body := range map[string]string{"success": okBody, "error": errBody, "delete": delBody, "logs": logs.String()} {
		if strings.Contains(body, testSetupToken) {
			t.Errorf("the %s output contains the token: %s", name, body)
		}
		// A prefix match too: a truncated token is still most of a secret.
		if strings.Contains(body, testSetupToken[:24]) {
			t.Errorf("the %s output contains a token prefix: %s", name, body)
		}
	}
	// The log must still be useful — it is how an operator learns a rotation
	// landed — so assert the non-secret half is there.
	if !strings.Contains(logs.String(), "stored a long-lived claude setup-token") {
		t.Errorf("the store was not logged at all: %s", logs.String())
	}
	if !strings.Contains(logs.String(), "2027-09-15") {
		t.Errorf("the log omits the expiry an operator needs: %s", logs.String())
	}
}

// TestSetupTokenEndpointsGatedOff covers Q3's dormancy requirement: with the
// experimental gate closed the entry points are not part of this daemon's
// surface at all, so no token can be created — which is also what keeps the
// ungated consumption path in internal/agent unreachable by default.
func TestSetupTokenEndpointsGatedOff(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	s := newSummaryTestServer(t, now)
	home := t.TempDir()
	s.claudeAuth.home = home
	t.Setenv(claudeSetupTokenGateEnvVar, "")

	if w := postSetupToken(t, s, testSetupToken, ""); w.Code != http.StatusNotFound {
		t.Errorf("POST with the gate closed returned %d, want 404 — body=%s", w.Code, w.Body.String())
	}
	if w := authedAPI(t, s, http.MethodDelete, "/api/v1/claude-auth/setup-token", ""); w.Code != http.StatusNotFound {
		t.Errorf("DELETE with the gate closed returned %d, want 404", w.Code)
	}
	if _, ok := agent.ReadClaudeSetupToken(home); ok {
		t.Error("a token was stored with the gate closed")
	}
	// A truthy-looking but wrong value must not open the gate: an operator who
	// writes =0 or =false means the opposite of enabling it.
	for _, v := range []string{"0", "false", "1", "on", "true", "Experimental"} {
		t.Setenv(claudeSetupTokenGateEnvVar, v)
		if claudeSetupTokenEnabled() {
			t.Errorf("%s=%q opened the gate", claudeSetupTokenGateEnvVar, v)
		}
	}
}

// TestSetupTokenEndpointsRequireAuth keeps the entry points operator-only. An
// anonymous caller must not be able to swap the credential the whole fleet
// authenticates with, and must not learn whether the gate is open either —
// hence the 401 ahead of the gate check.
func TestSetupTokenEndpointsRequireAuth(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	s, home := newSetupTokenServer(t, now)

	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		req := httptest.NewRequest(method, "/api/v1/claude-auth/setup-token",
			strings.NewReader(`{"token":"`+testSetupToken+`"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("anonymous %s returned %d, want 401", method, w.Code)
		}
	}
	if _, ok := agent.ReadClaudeSetupToken(home); ok {
		t.Error("an anonymous call stored a token")
	}
}

// TestSetupTokenRemoveRevertsToOAuth covers the escape hatch that makes the mode
// safe to try at all: removing the token puts the fleet back on the
// subscription session without an operator having to shell into the Pod.
func TestSetupTokenRemoveRevertsToOAuth(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	s, home := newSetupTokenServer(t, now)
	// A live session file behind the token, so the revert has somewhere to land.
	writeCredsFile(t, home, now.Add(4*time.Hour))

	if w := postSetupToken(t, s, testSetupToken, ""); w.Code != http.StatusOK {
		t.Fatalf("paste failed: %d %s", w.Code, w.Body.String())
	}
	w := authedAPI(t, s, http.MethodDelete, "/api/v1/claude-auth/setup-token", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var st claudeAuthStatus
	decode(t, w, &st)
	if st.Mode != agent.ClaudeCredentialModeOAuth {
		t.Errorf("Mode = %q, want oauth after removal", st.Mode)
	}
	if !st.Connected || st.Expired {
		t.Errorf("Connected/Expired = %v/%v — the session file behind the token should be reported now",
			st.Connected, st.Expired)
	}
	if _, ok := agent.ReadClaudeSetupToken(home); ok {
		t.Error("the token file survived the delete")
	}
	// Removing an absent token is success, so a double-delete cannot wedge the
	// operator out of reverting.
	if w := authedAPI(t, s, http.MethodDelete, "/api/v1/claude-auth/setup-token", ""); w.Code != http.StatusOK {
		t.Errorf("second DELETE returned %d, want 200", w.Code)
	}
}

// TestSetupTokenStatusExpiryWindow pins the 30-day heads-up, not the session's
// 7. Rotating a setup-token needs a browser and a subscription login, so the
// warning has to be long enough to schedule the chore rather than long enough
// to react to an outage.
func TestSetupTokenStatusExpiryWindow(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name         string
		expiresIn    time.Duration
		wantSoon     bool
		wantDays     int
		wantExpired  bool
		wantInWindow bool
	}{
		{name: "a fresh year-long token is quiet", expiresIn: 365 * 24 * time.Hour},
		{name: "still quiet just outside the window", expiresIn: 31 * 24 * time.Hour},
		{name: "inside the 30-day window", expiresIn: 20 * 24 * time.Hour, wantSoon: true, wantDays: 20},
		{name: "a week out, which the session window would also catch", expiresIn: 6 * 24 * time.Hour, wantSoon: true, wantDays: 6},
		{name: "expired", expiresIn: -time.Hour, wantExpired: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, home := newSetupTokenServer(t, now)
			rec, err := agent.NewClaudeSetupToken(testSetupToken, now, now.Add(tc.expiresIn), agent.ClaudeSetupTokenSourceOperator)
			if err != nil {
				t.Fatal(err)
			}
			if err := agent.WriteClaudeSetupToken(home, rec); err != nil {
				t.Fatal(err)
			}
			st := s.claudeAuth.Status()
			if st.ExpiringSoon != tc.wantSoon {
				t.Errorf("ExpiringSoon = %v, want %v", st.ExpiringSoon, tc.wantSoon)
			}
			if st.DaysUntilExpiry != tc.wantDays {
				t.Errorf("DaysUntilExpiry = %d, want %d", st.DaysUntilExpiry, tc.wantDays)
			}
			if st.Expired != tc.wantExpired {
				t.Errorf("Expired = %v, want %v", st.Expired, tc.wantExpired)
			}
			if st.Mode != agent.ClaudeCredentialModeSetupToken {
				t.Errorf("Mode = %q, want setup-token", st.Mode)
			}
		})
	}
}

// TestSetupTokenStatusIgnoresSessionFile is the defect this mode would otherwise
// ship: with a token in use, reporting the session file's health would have the
// UI tell the operator to reconnect a flow the fleet is not using — or call the
// fleet healthy while every run failed on the token. An EXPIRED session file
// behind a live token must report connected and unexpired.
func TestSetupTokenStatusIgnoresSessionFile(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	s, home := newSetupTokenServer(t, now)
	writeCredsFile(t, home, now.Add(-30*24*time.Hour))

	// Baseline: with no token stored, that lapsed session file is the fleet's
	// credential and the status says so.
	if st := s.claudeAuth.Status(); !st.Connected || !st.Expired || st.Mode != agent.ClaudeCredentialModeOAuth {
		t.Fatalf("with no token the lapsed session file should drive the status: %+v", st)
	}

	if w := postSetupToken(t, s, testSetupToken, ""); w.Code != http.StatusOK {
		t.Fatalf("paste failed: %d %s", w.Code, w.Body.String())
	}
	st := s.claudeAuth.Status()
	if !st.Connected || st.Expired {
		t.Errorf("Connected/Expired = %v/%v — the live token must drive the status, not the lapsed session file",
			st.Connected, st.Expired)
	}
	if st.ExpiresAt != now.Add(365*24*time.Hour).Format(time.RFC3339) {
		t.Errorf("ExpiresAt = %q, want the token's expiry", st.ExpiresAt)
	}
	if st.SubscriptionType != "" {
		t.Errorf("SubscriptionType = %q — that is the session file's field, not the token's", st.SubscriptionType)
	}
	if !st.SetupTokenEnabled {
		t.Error("SetupTokenEnabled = false with the gate open; the SPA would hide the card that manages the live token")
	}
}

// TestPastedTokenRejectionIsLogged: a rejected paste used to return a 400 and
// leave no trace, so an operator reporting "I pasted it and nothing happened"
// could not be told apart from one who never pressed the button (#1449). Every
// rejection must now log, with enough shape to name the mistake and none of the
// input.
func TestPastedTokenRejectionIsLogged(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)

	// The three mistakes the card's own help text warns about, plus the one the
	// mobile clipboard makes: the sign-in URL, the authorization code, a token
	// that wrapped across lines, and a good token with a bad expiry.
	for _, tc := range []struct {
		name      string
		token     string
		expiresAt string
		wantAttrs []string
	}{
		{
			name:      "the sign-in URL",
			token:     "https://claude.com/cai/oauth/authorize?code=true&client_id=abc&state=st",
			wantAttrs: []string{`"has_oat_prefix":false`, `"looks_like_url":true`},
		},
		{
			name:      "the authorization code",
			token:     "ac_0123456789abcdef0123456789abcdef#0123456789abcdef0123456789abcdef",
			wantAttrs: []string{`"has_oat_prefix":false`, `"has_hash":true`},
		},
		{
			name:      "a token that wrapped across lines",
			token:     testSetupToken[:30] + "\n" + testSetupToken[30:],
			wantAttrs: []string{`"has_oat_prefix":true`, `"has_inner_whitespace":true`},
		},
		{
			name:      "a good token with an unparseable expiry",
			token:     testSetupToken,
			expiresAt: "next september",
			wantAttrs: []string{`"has_oat_prefix":true`, `"expiry_given":true`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, home := newSetupTokenServer(t, now)
			logs := captureLogs(t)

			if w := postSetupToken(t, s, tc.token, tc.expiresAt); w.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400, body=%s", w.Code, w.Body.String())
			}
			if _, ok := agent.ReadClaudeSetupToken(home); ok {
				t.Error("a rejected paste was stored")
			}

			out := logs.String()
			if !strings.Contains(out, "rejected a pasted setup-token") {
				t.Fatalf("the rejection was not logged: %s", out)
			}
			for _, want := range tc.wantAttrs {
				if !strings.Contains(out, want) {
					t.Errorf("the log is missing %s: %s", want, out)
				}
			}
			// The shape, never the input. A rejected paste is still a secret.
			if strings.Contains(out, tc.token) || strings.Contains(out, testSetupToken[:24]) {
				t.Errorf("the log echoes the pasted value: %s", out)
			}
		})
	}
}

// TestSetupTokenGateRejectionsAreLogged: a 404 from the closed gate and a 401
// from an anonymous caller are indistinguishable from a working endpoint in the
// browser, so both must say so in the log.
func TestSetupTokenGateRejectionsAreLogged(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)

	t.Run("gate closed", func(t *testing.T) {
		s, _ := newSetupTokenServer(t, now)
		t.Setenv(claudeSetupTokenGateEnvVar, "")
		logs := captureLogs(t)

		if w := postSetupToken(t, s, testSetupToken, ""); w.Code != http.StatusNotFound {
			t.Fatalf("status %d, want 404", w.Code)
		}
		if out := logs.String(); !strings.Contains(out, "the experimental gate is closed") {
			t.Errorf("the closed gate was not logged: %s", out)
		}
	})

	t.Run("unauthenticated", func(t *testing.T) {
		s, _ := newSetupTokenServer(t, now)
		logs := captureLogs(t)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/claude-auth/setup-token",
			strings.NewReader(`{"token":"`+testSetupToken+`"}`))
		w := httptest.NewRecorder()
		s.mux.ServeHTTP(w, req)

		if w.Code != http.StatusUnauthorized {
			t.Fatalf("status %d, want 401", w.Code)
		}
		out := logs.String()
		if !strings.Contains(out, "rejected an unauthenticated setup-token request") {
			t.Errorf("the anonymous request was not logged: %s", out)
		}
		if strings.Contains(out, testSetupToken[:24]) {
			t.Errorf("the log echoes the token: %s", out)
		}
	})
}

// TestSetupTokenIsVerifiedBeforeItIsStored: a paste can lose a character to a
// clipboard just as a capture can lose one to a repaint, and the shape check
// cannot tell. Storing an unusable token parks every loop, so the API has to say
// it works first.
func TestSetupTokenIsVerifiedBeforeItIsStored(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	s, home := newSetupTokenServer(t, now)
	s.claudeAuth.verifyToken = func(context.Context, string) error {
		return fmt.Errorf("%w: 401 OAuth access token is invalid", errTokenRejected)
	}
	logs := captureLogs(t)

	w := postSetupToken(t, s, testSetupToken, "")

	if w.Code == http.StatusOK {
		t.Fatalf("an unverified token was accepted: %s", w.Body.String())
	}
	if _, ok := agent.ReadClaudeSetupToken(home); ok {
		t.Error("an unverified token was stored")
	}
	if !strings.Contains(w.Body.String(), "did not verify") {
		t.Errorf("the error does not say what happened: %s", w.Body.String())
	}
	for _, out := range []string{w.Body.String(), logs.String()} {
		if strings.Contains(out, testSetupToken[:24]) {
			t.Errorf("the token leaked: %s", out)
		}
	}
}

// TestRemoveStagedFilesRefusesWithoutAPredicate: the predicate is what tells a
// staged file holding the credential from one that does not, and four rounds of
// this leak came from guessing at it. A nil one must fail loudly rather than
// delete nothing and report success.
func TestRemoveStagedFilesRefusesWithoutAPredicate(t *testing.T) {
	n, err := agent.RemoveStagedSetupTokenFiles(t.TempDir(), nil)

	if err == nil {
		t.Fatal("a nil predicate was accepted")
	}
	if n != 0 {
		t.Errorf("removed %d files without a predicate", n)
	}
}

// TestSetupTokenShapeAcceptsAnyVersion: the prefix is "sk-ant-oat", which is
// what the CLI's own string table carries. Hardcoding a version suffix
// ("sk-ant-oat01") is what cost a minted credential on 2026-10-05 — it rejected
// the token the CLI had just printed, on both the mint and the paste path.
func TestSetupTokenShapeAcceptsAnyVersion(t *testing.T) {
	body := "-AAAABBBBCCCCDDDDEEEEFFFFGGGGHHHH_iiii-jjjj"

	for _, token := range []string{
		"sk-ant-oat01" + body,
		"sk-ant-oat02" + body,
		"sk-ant-oat99" + body,
		"sk-ant-oat" + body,
	} {
		if err := validateSetupTokenShape(token); err != nil {
			t.Errorf("%.14s… was rejected: %v", token, err)
		}
	}
	// Still not anything: a different credential class must not pass.
	for _, token := range []string{
		"sk-ant-api03" + body,
		"sk-ant-admin01" + body,
		"sk-ant-sid01" + body,
		"oat01" + body,
	} {
		if err := validateSetupTokenShape(token); err == nil {
			t.Errorf("%.14s… was accepted as a setup-token", token)
		}
	}
}
