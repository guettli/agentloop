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

// writeReviewerHold writes a reviewer-hold.json in the shape the loop runner
// persists when it parks a review lane (internal/loop/reviewhold.go). Mirrors
// writeQuotaCooldown so the reviewer-hold banner is exercised via the same
// fixture pattern as the other daemon-wide banners.
func writeReviewerHold(t *testing.T, dataDir, loopName string, until, armedAt time.Time, agent, prompt, detail string) {
	t.Helper()
	dir := filepath.Join(dataDir, loopName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(struct {
		Until   time.Time `json:"until"`
		Prompt  string    `json:"prompt,omitempty"`
		Agent   string    `json:"agent,omitempty"`
		Detail  string    `json:"detail,omitempty"`
		ArmedAt time.Time `json:"armedAt,omitempty"`
	}{Until: until, Prompt: prompt, Agent: agent, Detail: detail, ArmedAt: armedAt})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, reviewerHoldFileName), body, 0o644); err != nil {
		t.Fatalf("write reviewer-hold: %v", err)
	}
}

// TestReviewHoldStatusEmpty: no loop has a reviewer-hold file, so the endpoint
// reports Active=false and the SPA banner hides.
func TestReviewHoldStatusEmpty(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s := newSummaryTestServer(t, now)

	w := authedAPI(t, s, "GET", "/api/v1/review-holds", "")
	if w.Code != 200 {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var st reviewHoldStatus
	decode(t, w, &st)
	if st.Active {
		t.Errorf("Active = true with no holds; got %+v", st)
	}
	if len(st.Loops) != 0 {
		t.Errorf("Loops = %v, want empty", st.Loops)
	}
}

// TestReviewHoldStatusHeld: a loop with a live reviewer-hold must set Active and
// carry the loop, agent, cause and the episode start so the banner can name the
// fault without inspecting the tick engine.
func TestReviewHoldStatusHeld(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s := newSummaryTestServer(t, now)

	until := now.Add(20 * time.Minute)
	armed := now.Add(-90 * time.Minute)
	writeReviewerHold(t, s.cfg.Data.DataDir, "demo", until, armed, "gemini", "review", `acpx sessions ensure: No previous sessions found for this project`)

	w := authedAPI(t, s, "GET", "/api/v1/review-holds", "")
	if w.Code != 200 {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var st reviewHoldStatus
	decode(t, w, &st)
	if !st.Active {
		t.Fatalf("Active = false with a live hold; got %+v", st)
	}
	if len(st.Loops) != 1 || st.Loops[0].Name != "demo" {
		t.Fatalf("Loops = %+v, want [{demo …}]", st.Loops)
	}
	if st.Loops[0].Agent != "gemini" {
		t.Errorf("Agent = %q, want gemini", st.Loops[0].Agent)
	}
	if st.Loops[0].Detail == "" {
		t.Errorf("Detail is empty; the banner needs the cause")
	}
	if st.Loops[0].Since != armed.UTC().Format(time.RFC3339) {
		t.Errorf("Since = %q, want %q", st.Loops[0].Since, armed.UTC().Format(time.RFC3339))
	}
}

// TestReviewHoldStatusIgnoresExpired: an elapsed backstop is left on disk (its
// signature must survive, per the loop package), but it is NOT an active park —
// the banner must not show a stale hold.
func TestReviewHoldStatusIgnoresExpired(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s := newSummaryTestServer(t, now)

	writeReviewerHold(t, s.cfg.Data.DataDir, "demo", now.Add(-1*time.Minute), now.Add(-30*time.Minute), "gemini", "review", "stale")

	w := authedAPI(t, s, "GET", "/api/v1/review-holds", "")
	if w.Code != 200 {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var st reviewHoldStatus
	decode(t, w, &st)
	if st.Active || len(st.Loops) != 0 {
		t.Errorf("an elapsed hold must not be active; got %+v", st)
	}
}

// TestReviewHoldStatusRequiresAuth: the daemon-wide parked-lane state is
// operator-only, like /api/v1/agent-quota.
func TestReviewHoldStatusRequiresAuth(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s := newSummaryTestServer(t, now)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/review-holds", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated call returned %d, want 401", w.Code)
	}
}
