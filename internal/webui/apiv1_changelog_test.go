package webui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/buildinfo"
	"github.com/guettli/agentloop/internal/installhist"
	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// TestAPIv1GetChangelogAuthRequired guards that the endpoint sits behind the
// same auth middleware as the rest of /api/v1 (issue #864 explicitly asked
// for "not public").
func TestAPIv1GetChangelogAuthRequired(t *testing.T) {
	s, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/changelog", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("GET /api/v1/changelog without session: status %d, want 401 — body=%s", w.Code, w.Body.String())
	}
}

// TestAPIv1GetChangelogShape asserts the response bundle carries the
// commits+installs+current+repoURL fields the SPA expects and that a seeded
// install-history.json flows through unchanged.
func TestAPIv1GetChangelogShape(t *testing.T) {
	s, _ := newTestServer(t)

	// Seed install-history.json under the test server's DataDir so the
	// handler picks it up. Two rows so the order-preserving contract is
	// visible in the response.
	entries := []installhist.Entry{
		{Commit: "aaaa", Version: "v0.1.1", Host: "pod-2", FirstSeenAt: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)},
		{Commit: "bbbb", Version: "v0.1.0", Host: "pod-1", FirstSeenAt: time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)},
	}
	histPath := filepath.Join(s.cfg.Data.DataDir, installhist.Filename)
	b, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(histPath, b, 0o644); err != nil {
		t.Fatal(err)
	}

	w := authedAPI(t, s, http.MethodGet, "/api/v1/changelog", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var got apiv1.ChangelogView
	decode(t, w, &got)

	if got.RepoURL != buildinfo.RepoURL {
		t.Errorf("repoURL = %q, want %q", got.RepoURL, buildinfo.RepoURL)
	}
	if got.Current.Version == "" {
		t.Errorf("current.version must not be empty (buildinfo.Get falls back to \"dev\")")
	}
	if len(got.Installs) != 2 {
		t.Fatalf("installs len=%d, want 2 — got=%+v", len(got.Installs), got.Installs)
	}
	if got.Installs[0].Commit != "aaaa" || got.Installs[1].Commit != "bbbb" {
		t.Errorf("install order wrong: %+v", got.Installs)
	}
	if got.Installs[0].Version == nil || *got.Installs[0].Version != "v0.1.1" {
		t.Errorf("install[0].version = %v, want v0.1.1", got.Installs[0].Version)
	}
	// commits comes from the embedded changelog which is empty in a plain
	// `go test` build — the point of this assertion is that the field is at
	// least a non-nil slice so the SPA can iterate without a nil-guard.
	if got.Commits == nil {
		t.Errorf("commits must be an empty slice, not null")
	}
}
