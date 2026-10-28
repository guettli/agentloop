package webui

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	forges "github.com/git-pkgs/forge"
	gogithub "github.com/google/go-github/v82/github"

	"github.com/guettli/agentloop/internal/forgeauth"
	"github.com/guettli/agentloop/internal/forgetoken"
	"github.com/guettli/agentloop/internal/tracker"
	"github.com/guettli/agentloop/internal/webui/store"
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

	// The error names the personal token, so it can't be mistaken for the
	// shared one the banner was counting down.
	if ff.gotCredential != "personal example.com token of alice" {
		t.Errorf("client credential = %q, want the personal token's label", ff.gotCredential)
	}
	want := "post comment on forge as personal example.com token of alice: "
	if body := w.Body.String(); !strings.Contains(body, want) || !strings.Contains(body, "reconnect it") {
		t.Errorf("body = %s, want it to contain %q and a reconnect hint", body, want)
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
	fv.err = forgeauth.ErrUnauthorized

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

// TestChatDoesNotClearRejection: chat endpoints build the per-user client but
// make no forge call, so they must not count as proof the PAT works.
func TestChatDoesNotClearRejection(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	ff.commentErr = gitHub401()
	_ = authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/comments", `{"body":"hi"}`)

	seedParkedChat(t, s, "demo", "plan", 7)
	if w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues/7/chat", ""); w.Code != http.StatusOK {
		t.Fatalf("chat status %d, body=%s", w.Code, w.Body.String())
	}
	if st := getForgeAuth(t, s); st.Personal == nil || !st.Personal.Rejected {
		t.Fatalf("personal = %+v, want still rejected after a chat read", st.Personal)
	}
}

// TestSetLabels401MarksRejected: the wrapper covers every ForgeActor method,
// not just comments.
func TestSetLabels401MarksRejected(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	ff.issue = issueWithLabels(7, "loop/plan")
	ff.setErr = gitHub401()

	if w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/urgent", ""); w.Code != http.StatusBadGateway {
		t.Fatalf("urgent status %d, want 502 — body=%s", w.Code, w.Body.String())
	}
	if st := getForgeAuth(t, s); st.Personal == nil || !st.Personal.Rejected {
		t.Fatalf("personal = %+v, want rejected after a 401 on SetLabels", st.Personal)
	}
}

// TestForgeAuthReverify403NotRejected: GitHub answers 403 on a rate limit,
// which says nothing about the PAT being revoked.
func TestForgeAuthReverify403NotRejected(t *testing.T) {
	s, _, fv := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	later := s.now().Add(personalTokenReverifyInterval + time.Minute)
	s.SetClock(func() time.Time { return later })
	fv.err = forgeauth.ErrInvalidToken

	if st := getForgeAuth(t, s); st.Personal == nil || st.Personal.Rejected {
		t.Fatalf("personal = %+v, want not rejected on a 403", st.Personal)
	}
}

// TestForgeAuthUndecryptableTokenRejected: a PAT sealed under a rotated key
// is reported once as rejected and not retried on every poll.
func TestForgeAuthUndecryptableTokenRejected(t *testing.T) {
	s, _, fv := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	fi, _, err := s.cfg.Store.GetForgeIdentity("alice")
	if err != nil {
		t.Fatal(err)
	}
	fi.TokenEnc = "bm90LXNlYWxlZA=="
	if err := s.cfg.Store.PutForgeIdentity(fi); err != nil {
		t.Fatal(err)
	}
	later := s.now().Add(personalTokenReverifyInterval + time.Minute)
	s.SetClock(func() time.Time { return later })

	if st := getForgeAuth(t, s); st.Personal == nil || !st.Personal.Rejected {
		t.Fatalf("personal = %+v, want rejected", st.Personal)
	}
	if fv.gotToken != "" {
		t.Fatalf("verifier called with an undecryptable token")
	}
	stored, _, err := s.cfg.Store.GetForgeIdentity("alice")
	if err != nil {
		t.Fatal(err)
	}
	if !stored.LastVerifiedAt.Equal(later) {
		t.Errorf("LastVerifiedAt = %v, want %v so polls stop retrying", stored.LastVerifiedAt, later)
	}
}

// TestUpdateForgeIdentitySkipsReplacedIdentity: a re-verify that started
// before a reconnect or disconnect must not write the old record back.
func TestUpdateForgeIdentitySkipsReplacedIdentity(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	old, _, err := s.cfg.Store.GetForgeIdentity("alice")
	if err != nil {
		t.Fatal(err)
	}

	// Reconnect with a new PAT.
	connectForge(t, s, "alice", "alice")
	ok, err := s.cfg.Store.UpdateForgeIdentity("alice", old.TokenEnc, func(fi *store.ForgeIdentity) {
		fi.RejectedAt = s.now()
	})
	if err != nil || ok {
		t.Fatalf("update after reconnect: ok=%v err=%v, want skipped", ok, err)
	}
	cur, _, _ := s.cfg.Store.GetForgeIdentity("alice")
	if !cur.RejectedAt.IsZero() || cur.TokenEnc == old.TokenEnc {
		t.Fatalf("reconnected identity was clobbered: %+v", cur)
	}

	// Disconnect.
	if err := s.cfg.Store.DeleteForgeIdentity("alice"); err != nil {
		t.Fatal(err)
	}
	ok, err = s.cfg.Store.UpdateForgeIdentity("alice", cur.TokenEnc, func(fi *store.ForgeIdentity) {
		fi.RejectedAt = s.now()
	})
	if err != nil || ok {
		t.Fatalf("update after disconnect: ok=%v err=%v, want skipped", ok, err)
	}
	if _, found, _ := s.cfg.Store.GetForgeIdentity("alice"); found {
		t.Fatal("disconnected identity was resurrected")
	}
}
