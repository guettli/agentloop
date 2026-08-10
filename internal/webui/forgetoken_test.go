package webui

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/forgetoken"
)

// TestForgeAuthStatusEmpty covers the daemon at rest: a nil / empty tracker
// reports a healthy, reachable token so the SPA banner hides.
func TestForgeAuthStatusEmpty(t *testing.T) {
	now := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)
	s := newSummaryTestServer(t, now)

	w := authedAPI(t, s, "GET", "/api/v1/forge-auth", "")
	if w.Code != 200 {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var st forgeAuthStatus
	decode(t, w, &st)
	if st.Unauthorized || st.ExpiringSoon {
		t.Errorf("expected a healthy token; got %+v", st)
	}
}

// TestForgeAuthStatusUnauthorized is the issue-#973 action-required path: a
// loop whose forge calls are 401ing must set Unauthorized and name the loop.
func TestForgeAuthStatusUnauthorized(t *testing.T) {
	now := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)
	s := newSummaryTestServer(t, now)
	tr := forgetoken.New()
	tr.NoteFailure("agentloop", "https://github.com/x/y", time.Time{}, now)
	tr.NoteOK("healthy", "https://github.com/a/b", now.Add(30*24*time.Hour), now)
	s.cfg.ForgeAuth = tr

	w := authedAPI(t, s, "GET", "/api/v1/forge-auth", "")
	var st forgeAuthStatus
	decode(t, w, &st)
	if !st.Unauthorized {
		t.Fatalf("Unauthorized = false with a 401ing loop; got %+v", st)
	}
	if len(st.UnauthorizedLoops) != 1 || st.UnauthorizedLoops[0] != "agentloop" {
		t.Fatalf("UnauthorizedLoops = %v, want [agentloop]", st.UnauthorizedLoops)
	}
}

// TestForgeAuthStatusExpiringSoon is the issue-#973 heads-up path: a still-valid
// token within a week of expiry sets ExpiringSoon with a day count so the SPA
// renders the low-severity banner.
func TestForgeAuthStatusExpiringSoon(t *testing.T) {
	now := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)
	s := newSummaryTestServer(t, now)
	tr := forgetoken.New()
	// Two loops share the token; the soonest expiry (3 days) drives the banner.
	tr.NoteOK("alpha", "r", now.Add(3*24*time.Hour+time.Hour), now)
	tr.NoteOK("beta", "r", now.Add(6*24*time.Hour), now)
	s.cfg.ForgeAuth = tr

	w := authedAPI(t, s, "GET", "/api/v1/forge-auth", "")
	var st forgeAuthStatus
	decode(t, w, &st)
	if st.Unauthorized {
		t.Fatalf("Unauthorized = true for a valid token; got %+v", st)
	}
	if !st.ExpiringSoon {
		t.Fatalf("ExpiringSoon = false within the window; got %+v", st)
	}
	if st.DaysUntilExpiry != 3 {
		t.Errorf("DaysUntilExpiry = %d, want 3 (soonest expiry)", st.DaysUntilExpiry)
	}
}

// TestForgeAuthStatusHealthyFarExpiry: a token weeks from expiry reports its
// expiry but must not raise the heads-up banner.
func TestForgeAuthStatusHealthyFarExpiry(t *testing.T) {
	now := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)
	s := newSummaryTestServer(t, now)
	tr := forgetoken.New()
	tr.NoteOK("alpha", "r", now.Add(30*24*time.Hour), now)
	s.cfg.ForgeAuth = tr

	w := authedAPI(t, s, "GET", "/api/v1/forge-auth", "")
	var st forgeAuthStatus
	decode(t, w, &st)
	if st.ExpiringSoon {
		t.Errorf("ExpiringSoon = true for a token weeks away; got %+v", st)
	}
	if st.ExpiresAt == "" {
		t.Errorf("ExpiresAt should be reported even for a healthy token; got %+v", st)
	}
}

// TestForgeAuthStatusRequiresAuth guards the endpoint against anonymous polls.
func TestForgeAuthStatusRequiresAuth(t *testing.T) {
	s := newSummaryTestServer(t, time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/forge-auth", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated call returned %d, want 401", w.Code)
	}
}
