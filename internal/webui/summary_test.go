package webui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSummaryEndpointShape exercises the JSON shape the cluster-status CLI
// will decode. The on-disk fixtures are the same shape used by
// TestSummariesEndToEnd so the assertions stay focused on the *endpoint*
// (Loops ordering, badge, cooldown surfacing) rather than re-testing classify.
func TestSummaryEndpointShape(t *testing.T) {
	s := newSummaryTestServer(t, time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))

	// One issue with a successful plan run → Done bucket.
	writeIssue(t, s.cfg.Data.DataDir, "demo", 1, issueFixture{
		prompt:    "plan",
		session:   "agentloop-r-issue-1",
		runStart:  time.Date(2026, 6, 1, 11, 30, 0, 0, time.UTC),
		runOutput: stopReasonResult("end_turn"),
	})
	// Write a cooldown.json so the endpoint surfaces it. The until value is
	// in the leader's future so it must be reported as still-in-cooldown.
	cdUntil := time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC)
	writeCooldown(t, s.cfg.Data.DataDir, "demo", cdUntil)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/summary", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type %q", ct)
	}

	var got SummaryAPI
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\nbody=%s", err, w.Body.String())
	}
	if got.Totals.Done != 1 || got.Totals.Total != 1 {
		t.Errorf("Totals = %+v, want Done=1 Total=1", got.Totals)
	}
	if len(got.Loops) != 1 {
		t.Fatalf("Loops len = %d, want 1: %+v", len(got.Loops), got.Loops)
	}
	loop := got.Loops[0]
	if loop.Name != "demo" {
		t.Errorf("Loops[0].Name = %q", loop.Name)
	}
	if loop.Summary.Done != 1 {
		t.Errorf("Loops[0].Summary.Done = %d, want 1", loop.Summary.Done)
	}
	if loop.Badge.Kind == "" {
		t.Errorf("Loops[0].Badge.Kind must be set")
	}
	if !loop.Cooldown.Held {
		t.Errorf("Loops[0].Cooldown.Held = false, want true (file present)")
	}
	if !loop.Cooldown.Until.Equal(cdUntil) {
		t.Errorf("Loops[0].Cooldown.Until = %s, want %s", loop.Cooldown.Until, cdUntil)
	}
	if got.Now.IsZero() {
		t.Errorf("Now must be set so the CLI can compute durations")
	}
}

// TestSummaryEndpointMethodGuard makes sure the route only accepts GET — a
// stray POST should not silently succeed (it would be a 200 from the catch-
// all mux otherwise, and the CLI assumes GET semantics).
func TestSummaryEndpointMethodGuard(t *testing.T) {
	s := newSummaryTestServer(t, time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/summary", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/v1/summary status %d, want 405", w.Code)
	}
}

// TestSummaryEndpointMultipleLoopsSorted writes two loops to verify the API
// returns them in a deterministic (name-sorted) order so the CLI table is
// stable across runs.
func TestSummaryEndpointMultipleLoopsSorted(t *testing.T) {
	loopDir := t.TempDir()
	writeMinimalLoop(t, loopDir, "zeta")
	writeMinimalLoop(t, loopDir, "alpha")
	s := newSummaryTestServerFromLoopDir(t, loopDir, time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/summary", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var got SummaryAPI
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.Loops) != 2 {
		t.Fatalf("Loops len = %d", len(got.Loops))
	}
	if got.Loops[0].Name != "alpha" || got.Loops[1].Name != "zeta" {
		t.Errorf("Loops names = [%q, %q], want sorted [alpha, zeta]",
			got.Loops[0].Name, got.Loops[1].Name)
	}
}

// TestBuildSummaryReadsCooldownDirectly is a focused unit test on the
// non-HTTP path: it ensures the merge of Summaries + Cooldown survives a
// loop whose cooldown is "expired" (file present, until in the past). The
// endpoint reports it as Held=true so the CLI can render "expired at …" —
// only a zero/absent until is reported as Held=false.
func TestBuildSummaryReadsCooldownDirectly(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s := newSummaryTestServer(t, now)

	pastUntil := now.Add(-time.Hour)
	writeCooldown(t, s.cfg.Data.DataDir, "demo", pastUntil)

	got, err := s.buildSummary(now)
	if err != nil {
		t.Fatalf("buildSummary: %v", err)
	}
	if len(got.Loops) != 1 {
		t.Fatalf("Loops len = %d", len(got.Loops))
	}
	cd := got.Loops[0].Cooldown
	if !cd.Held {
		t.Errorf("Cooldown.Held = false, want true even when expired (file is present)")
	}
	if !cd.Until.Equal(pastUntil) {
		t.Errorf("Cooldown.Until = %s, want %s", cd.Until, pastUntil)
	}
}

// newSummaryTestServer wires a Server with a minimal one-loop layout on
// disk. It builds on the same helpers TestSummariesEndToEnd already uses so
// the fixtures stay in one place.
func newSummaryTestServer(t *testing.T, now time.Time) *Server {
	t.Helper()
	loopDir := t.TempDir()
	writeMinimalLoop(t, loopDir, "demo")
	return newSummaryTestServerFromLoopDir(t, loopDir, now)
}

// newSummaryTestServerFromLoopDir imports every loop/*/ tree in loopDir into a
// fresh in-memory config store and wires it into a Server. Used by tests that
// need to control the repo set themselves (multi-repo, empty).
func newSummaryTestServerFromLoopDir(t *testing.T, loopDir string, now time.Time) *Server {
	t.Helper()
	s, _ := newTestServerFromLoopDir(t, loopDir)
	s.SetClock(func() time.Time { return now })
	return s
}

func writeMinimalLoop(t *testing.T, loopDir, name string) {
	t.Helper()
	dir := filepath.Join(loopDir, name)
	if err := os.MkdirAll(filepath.Join(dir, "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"),
		[]byte("repoURL: https://example.com/x/"+name+"\nusernames: [alice]\ndefaultPrompts: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "prompts", "plan.md"),
		[]byte("---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-in-process\noutputLabel: loop/plan-done\n---\nplan body\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeCooldown(t *testing.T, dataDir, loopName string, until time.Time) {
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
		t.Fatal(err)
	}
}
