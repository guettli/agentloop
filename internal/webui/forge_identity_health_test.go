package webui

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	forges "github.com/git-pkgs/forge"
	gogithub "github.com/google/go-github/v82/github"

	"github.com/guettli/agentloop/internal/forgeauth"
	"github.com/guettli/agentloop/internal/forgetoken"
	"github.com/guettli/agentloop/internal/tracker"
)

func getForgeAuth(t *testing.T, s *Server) forgeAuthStatus {
	t.Helper()
	w := authedAPI(t, s, http.MethodGet, "/api/v1/forge-auth", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var st forgeAuthStatus
	decode(t, w, &st)
	return st
}

func gitHub401() error {
	return &gogithub.ErrorResponse{
		Response: &http.Response{StatusCode: http.StatusUnauthorized},
		Message:  "Bad credentials",
	}
}

func TestIsForgeAuthRejected(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"go-github 401", fmt.Errorf("post: %w", gitHub401()), true},
		{"go-github 404", &gogithub.ErrorResponse{Response: &http.Response{StatusCode: http.StatusNotFound}}, false},
		{"forge HTTPError 401", &forges.HTTPError{StatusCode: http.StatusUnauthorized}, true},
		{"forge HTTPError 500", &forges.HTTPError{StatusCode: http.StatusInternalServerError}, false},
		{"tracker auth failure", fmt.Errorf("%w", tracker.ErrForgeAuth), true},
		{"plain error", errors.New("boom"), false},
	}
	for _, tc := range cases {
		if got := isForgeAuthRejected(tc.err); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestCommentWith401MarksPersonalTokenRejected is the incident behind this
// change: the shared token was healthy, the user's own PAT was revoked, and
// the comment failed with a raw 401 under a banner about the shared token.
func TestCommentWith401MarksPersonalTokenRejected(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	ff.commentErr = gitHub401()

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/comments", `{"body":"hi"}`)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status %d, want 502 — body=%s", w.Code, w.Body.String())
	}

	st := getForgeAuth(t, s)
	if st.Personal == nil {
		t.Fatal("personal status missing")
	}
	if !st.Personal.Rejected || st.Personal.RejectedAt == "" {
		t.Fatalf("personal = %+v, want rejected", st.Personal)
	}
	if st.Personal.Login != "alice" || st.Personal.Domain != "example.com" {
		t.Errorf("personal identity = %s@%s", st.Personal.Login, st.Personal.Domain)
	}

	// A later successful action proves the PAT is accepted again.
	ff.commentErr = nil
	w = authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/comments", `{"body":"hi"}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status %d, want 202 — body=%s", w.Code, w.Body.String())
	}
	if st := getForgeAuth(t, s); st.Personal == nil || st.Personal.Rejected {
		t.Fatalf("personal = %+v, want not rejected after a successful action", st.Personal)
	}
}

// TestCommentNon401DoesNotMarkRejected: a forge outage is not a bad token.
func TestCommentNon401DoesNotMarkRejected(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	ff.commentErr = &forges.HTTPError{StatusCode: http.StatusBadGateway}

	_ = authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/comments", `{"body":"hi"}`)
	if st := getForgeAuth(t, s); st.Personal == nil || st.Personal.Rejected {
		t.Fatalf("personal = %+v, want not rejected", st.Personal)
	}
}

// TestForgeAuthReverifiesStalePersonalToken: once the last check is older than
// the re-verify interval the status poll asks the forge again and records a
// rejection without the user first having to fail an action.
func TestForgeAuthReverifiesStalePersonalToken(t *testing.T) {
	s, _, fv := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	later := s.now().Add(personalTokenReverifyInterval + time.Minute)
	s.SetClock(func() time.Time { return later })
	fv.err = forgeauth.ErrInvalidToken

	st := getForgeAuth(t, s)
	if fv.gotToken != "agl_user_pat" {
		t.Fatalf("verifier token = %q, want the stored PAT", fv.gotToken)
	}
	if st.Personal == nil || !st.Personal.Rejected {
		t.Fatalf("personal = %+v, want rejected", st.Personal)
	}
}

// TestForgeAuthSkipsFreshPersonalToken: a recently verified PAT is not
// re-checked on every 30s poll.
func TestForgeAuthSkipsFreshPersonalToken(t *testing.T) {
	s, _, fv := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")

	st := getForgeAuth(t, s)
	if fv.gotToken != "" {
		t.Fatalf("verifier called for a fresh identity")
	}
	if st.Personal == nil || st.Personal.Rejected || st.Personal.ExpiringSoon || st.Personal.Expired {
		t.Fatalf("personal = %+v, want healthy", st.Personal)
	}
}

// TestForgeAuthPersonalExpiringSoon: a successful re-verify refreshes the
// expiry and clears a previous rejection.
func TestForgeAuthPersonalExpiringSoon(t *testing.T) {
	s, ff, fv := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	ff.commentErr = gitHub401()
	_ = authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/comments", `{"body":"hi"}`)

	later := s.now().Add(personalTokenReverifyInterval + time.Minute)
	s.SetClock(func() time.Time { return later })
	fv.id = &forgeauth.Identity{Login: "alice", ExpiresAt: later.Add(3*24*time.Hour + time.Hour)}

	st := getForgeAuth(t, s)
	if st.Personal == nil {
		t.Fatal("personal status missing")
	}
	if st.Personal.Rejected {
		t.Errorf("rejection not cleared by a successful re-verify: %+v", st.Personal)
	}
	if !st.Personal.ExpiringSoon || st.Personal.DaysUntilExpiry != 3 {
		t.Errorf("personal = %+v, want expiring in 3 days", st.Personal)
	}
}

// TestForgeAuthNoPersonalWithoutIdentity: a user without a connected identity
// gets no personal section.
func TestForgeAuthNoPersonalWithoutIdentity(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	if st := getForgeAuth(t, s); st.Personal != nil {
		t.Fatalf("personal = %+v, want nil", st.Personal)
	}
}

// TestForgeAuthNamesTokenSource: the shared-token banner says which variable
// to rotate.
func TestForgeAuthNamesTokenSource(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_shared")
	now := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)
	s := newSummaryTestServer(t, now)
	tr := forgetoken.New()
	tr.NoteOK("agentloop", "https://github.com/x/y", now.Add(4*24*time.Hour), now)
	s.cfg.ForgeAuth = tr

	st := getForgeAuth(t, s)
	if len(st.TokenSources) != 1 || st.TokenSources[0] != "GITHUB_TOKEN" {
		t.Fatalf("TokenSources = %v, want [GITHUB_TOKEN]", st.TokenSources)
	}
}
