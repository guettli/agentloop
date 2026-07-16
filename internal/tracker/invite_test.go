package tracker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	forges "github.com/git-pkgs/forge"
)

// TestInviteBotAsCollaboratorHappyPath covers the two-step flow the onboarder
// depends on for issue #883: the user's PAT PUTs the invite, and the bot's PAT
// PATCH-accepts the freshly-created invitation. Each request is verified for
// the correct authorization header so a regression that swapped the two
// tokens is caught immediately.
func TestInviteBotAsCollaboratorHappyPath(t *testing.T) {
	const (
		userToken = "user-tok"
		botToken  = "bot-tok"
		botLogin  = "guettlibot"
	)
	var (
		gotInvitePermission string
		gotInviteAuth       string
		gotAcceptAuth       string
		putHit              atomic.Int32
		patchHit            atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/repos/o/r/collaborators/"+botLogin:
			putHit.Add(1)
			gotInviteAuth = r.Header.Get("Authorization")
			var body struct {
				Permission string `json:"permission"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			gotInvitePermission = body.Permission
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id": 999}`))
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			// Called by InviteBotAsCollaborator via githubAuthenticatedLogin
			// to learn who the bot token is.
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"login": "` + botLogin + `"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/user/repository_invitations":
			// Bot polls its invitations feed to find the id to accept.
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 999, "repository": map[string]any{"full_name": "o/r"}},
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/user/repository_invitations/999":
			patchHit.Add(1)
			gotAcceptAuth = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	cli := &Client{
		owner:     "o",
		repo:      "r",
		token:     botToken,
		forgeType: forges.GitHub,
		apiBase:   srv.URL,
	}
	if err := cli.InviteBotAsCollaborator(context.Background(), userToken); err != nil {
		t.Fatalf("InviteBotAsCollaborator: %v", err)
	}
	if putHit.Load() != 1 {
		t.Errorf("PUT collaborator hits = %d, want 1", putHit.Load())
	}
	if patchHit.Load() != 1 {
		t.Errorf("PATCH invitation hits = %d, want 1", patchHit.Load())
	}
	if gotInvitePermission != "push" {
		t.Errorf("PUT body permission = %q, want %q", gotInvitePermission, "push")
	}
	if gotInviteAuth != "Bearer "+userToken {
		t.Errorf("invite Authorization = %q, want Bearer <user token>", gotInviteAuth)
	}
	if gotAcceptAuth != "Bearer "+botToken {
		t.Errorf("accept Authorization = %q, want Bearer <bot token>", gotAcceptAuth)
	}
}

// TestInviteBotAsCollaboratorAlreadyCollaborator covers GitHub's 204 branch on
// PUT collaborators — the target is already a direct collaborator (e.g. via an
// org membership grant), so the accept step is skipped.
func TestInviteBotAsCollaboratorAlreadyCollaborator(t *testing.T) {
	var patchHit atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/repos/o/r/collaborators/"):
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/user":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"login": "bot"}`))
		case r.URL.Path == "/user/repository_invitations":
			t.Error("no invitation lookup should happen on the 204 branch")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodPatch:
			patchHit.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()
	cli := &Client{owner: "o", repo: "r", token: "b", forgeType: forges.GitHub, apiBase: srv.URL}
	if err := cli.InviteBotAsCollaborator(context.Background(), "u"); err != nil {
		t.Fatalf("InviteBotAsCollaborator (already collaborator): %v", err)
	}
	if patchHit.Load() != 0 {
		t.Errorf("PATCH invitation hits = %d, want 0 (204 branch)", patchHit.Load())
	}
}

// TestInviteBotAsCollaboratorSurfacesInviteError covers the "user token isn't
// admin on the repo" case: the PUT returns 403, and the returned error carries
// the status code and forge body so the onboarder can surface it verbatim.
func TestInviteBotAsCollaboratorSurfacesInviteError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"login": "bot"}`))
		case r.Method == http.MethodPut:
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"Must have admin rights"}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()
	cli := &Client{owner: "o", repo: "r", token: "b", forgeType: forges.GitHub, apiBase: srv.URL}
	err := cli.InviteBotAsCollaborator(context.Background(), "u")
	if err == nil {
		t.Fatal("expected an error when the invite is forbidden")
	}
	if !strings.Contains(err.Error(), "HTTP 403") {
		t.Errorf("error missing status: %v", err)
	}
	if !strings.Contains(err.Error(), "Must have admin rights") {
		t.Errorf("error missing forge body: %v", err)
	}
}

// TestInviteBotAsCollaboratorNonGitHubRejected pins the guard: onboarding
// against a Gitea/GitLab backend must surface an actionable error rather than
// silently attempting an incompatible GitHub-shaped call.
func TestInviteBotAsCollaboratorNonGitHubRejected(t *testing.T) {
	cli := &Client{owner: "o", repo: "r", token: "b", forgeType: forges.GitLab, domain: "gitlab.com"}
	err := cli.InviteBotAsCollaborator(context.Background(), "u")
	if err == nil {
		t.Fatal("expected an error on non-GitHub forge")
	}
	if !strings.Contains(err.Error(), "not supported for auto-invite") {
		t.Errorf("error should name the unsupported branch: %v", err)
	}
}

// TestInviteBotAsCollaboratorMissingInvitation covers the race where the PUT
// succeeds but the fresh invitation is not yet observable on the bot's
// invitations feed. The onboarder surfaces this as a real error so the operator
// knows to accept the invite manually.
func TestInviteBotAsCollaboratorMissingInvitation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"login": "bot"}`))
		case r.Method == http.MethodPut:
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/user/repository_invitations":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()
	cli := &Client{owner: "o", repo: "r", token: "b", forgeType: forges.GitHub, apiBase: srv.URL}
	err := cli.InviteBotAsCollaborator(context.Background(), "u")
	if err == nil {
		t.Fatal("expected an error when no invitation is visible after the PUT")
	}
	if !strings.Contains(err.Error(), "no pending invitation") {
		t.Errorf("error should mention the missing invitation: %v", err)
	}
}
