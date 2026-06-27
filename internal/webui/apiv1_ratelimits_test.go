package webui

import (
	"net/http"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/ratelimits"
	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// TestListRateLimitsEmpty: an unwired tracker (or one with no active
// cooldowns) returns 200 with `active: []` so the SPA's banner can always
// render off this endpoint without branching on the response status.
func TestListRateLimitsEmpty(t *testing.T) {
	s, _ := newTestServer(t)
	w := authedAPI(t, s, http.MethodGet, "/api/v1/rate-limits", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var v apiv1.RateLimitsView
	decode(t, w, &v)
	if v.Active == nil {
		t.Fatal("Active is nil; want empty slice so SPA can iterate without a null guard")
	}
	if len(v.Active) != 0 {
		t.Errorf("Active = %d entries, want 0", len(v.Active))
	}
}

// TestListRateLimitsReportsActive: with a tracker wired and a freshly-noted
// rate-limit, the endpoint returns the entry with its kind / repo / reset
// preserved — the loop name and reset is what the SPA banner countdown
// renders against.
func TestListRateLimitsReportsActive(t *testing.T) {
	s, _ := newTestServer(t)
	rl := ratelimits.New()
	s.cfg.RateLimits = rl

	now := s.now()
	reset := now.Add(2 * time.Minute)
	rl.Note(ratelimits.State{
		Loop:         "demo",
		Repo:         "https://example.com/x/y",
		Kind:         ratelimits.KindSecondary,
		LimitedUntil: reset,
		ObservedAt:   now,
	})

	w := authedAPI(t, s, http.MethodGet, "/api/v1/rate-limits", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var v apiv1.RateLimitsView
	decode(t, w, &v)
	if len(v.Active) != 1 {
		t.Fatalf("Active = %d entries, want 1: %+v", len(v.Active), v.Active)
	}
	got := v.Active[0]
	if got.Loop != "demo" || got.Repo != "https://example.com/x/y" {
		t.Errorf("loop/repo = %q/%q, want demo/https://example.com/x/y", got.Loop, got.Repo)
	}
	if got.Kind != apiv1.Secondary {
		t.Errorf("kind = %q, want secondary", got.Kind)
	}
	if !got.LimitedUntil.Equal(reset) {
		t.Errorf("limitedUntil = %s, want %s", got.LimitedUntil, reset)
	}
}

// TestListRateLimitsPurgesExpired: an entry whose LimitedUntil has already
// passed disappears from the response — the banner clears on recovery
// without any explicit Clear call (issue #511 acceptance).
func TestListRateLimitsPurgesExpired(t *testing.T) {
	s, _ := newTestServer(t)
	rl := ratelimits.New()
	s.cfg.RateLimits = rl
	now := s.now()
	rl.Note(ratelimits.State{
		Loop:         "demo",
		Repo:         "https://example.com/x/y",
		Kind:         ratelimits.KindPrimary,
		LimitedUntil: now.Add(-1 * time.Second), // already expired
		ObservedAt:   now.Add(-2 * time.Minute),
	})
	w := authedAPI(t, s, http.MethodGet, "/api/v1/rate-limits", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	var v apiv1.RateLimitsView
	decode(t, w, &v)
	if len(v.Active) != 0 {
		t.Errorf("Active = %d entries, want 0 (expired entry must be purged)", len(v.Active))
	}
}
