package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	forges "github.com/git-pkgs/forge"
)

// TestCheckRepoWriteAccessPush covers the happy path: a repository whose
// permissions.push is true returns nil so the loop runs ensureLabels normally.
func TestCheckRepoWriteAccessPush(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"permissions": {"push": true}}`))
	}))
	defer srv.Close()
	cli := &Client{
		owner:     "o",
		repo:      "r",
		token:     "t",
		forgeType: forges.GitHub,
		apiBase:   srv.URL,
	}
	if err := cli.CheckRepoWriteAccess(context.Background()); err != nil {
		t.Fatalf("CheckRepoWriteAccess push:true: %v", err)
	}
}

// TestCheckRepoWriteAccessAdminCountsAsPush covers the admin-only token case:
// admin implies push so the check must not fail when only admin is true.
func TestCheckRepoWriteAccessAdminCountsAsPush(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"permissions": {"push": false, "admin": true}}`))
	}))
	defer srv.Close()
	cli := &Client{
		owner:     "o",
		repo:      "r",
		token:     "t",
		forgeType: forges.GitHub,
		apiBase:   srv.URL,
	}
	if err := cli.CheckRepoWriteAccess(context.Background()); err != nil {
		t.Fatalf("CheckRepoWriteAccess admin:true: %v", err)
	}
}

// TestCheckRepoWriteAccessNoPush models the issue-#468 incident: push:false
// must produce an ErrNoWriteAccess-wrapped error that names the identity, the
// repo, and the pending-invitation id if one is present.
func TestCheckRepoWriteAccessNoPush(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"permissions": {"push": false}}`))
		case "/user":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"login": "guettlibot"}`))
		case "/user/repository_invitations":
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id": 12345,
					"repository": map[string]any{
						"full_name": "o/r",
					},
				},
			})
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()
	cli := &Client{
		owner:     "o",
		repo:      "r",
		token:     "t",
		forgeType: forges.GitHub,
		apiBase:   srv.URL,
	}
	err := cli.CheckRepoWriteAccess(context.Background())
	if err == nil {
		t.Fatal("expected error on push:false")
	}
	if !errors.Is(err, ErrNoWriteAccess) {
		t.Fatalf("err must wrap ErrNoWriteAccess; got %v", err)
	}
	msg := err.Error()
	for _, want := range []string{"guettlibot", "o/r", "pending invitation", "12345"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error message missing %q: %s", want, msg)
		}
	}
}

// TestCheckRepoWriteAccessNoPushNoInvitation covers the second branch: no
// pending invitation surfaces a generic but still actionable hint.
func TestCheckRepoWriteAccessNoPushNoInvitation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"permissions": {"push": false}}`))
		case "/user":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"login": "bot"}`))
		case "/user/repository_invitations":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()
	cli := &Client{
		owner:     "o",
		repo:      "r",
		token:     "t",
		forgeType: forges.GitHub,
		apiBase:   srv.URL,
	}
	err := cli.CheckRepoWriteAccess(context.Background())
	if err == nil || !errors.Is(err, ErrNoWriteAccess) {
		t.Fatalf("expected ErrNoWriteAccess-wrapped error, got %v", err)
	}
	if !strings.Contains(err.Error(), "pending invitation counts as no access") {
		t.Errorf("error should mention the pending-invitation gotcha: %s", err.Error())
	}
}

// TestCheckRepoWriteAccessNonGitHubSkipped models the non-GitHub forge case:
// the preflight short-circuits and returns nil so existing GitLab/Gitea
// deployments are not affected by the new check.
func TestCheckRepoWriteAccessNonGitHubSkipped(t *testing.T) {
	cli := &Client{
		owner:     "o",
		repo:      "r",
		token:     "t",
		forgeType: forges.GitLab,
	}
	if err := cli.CheckRepoWriteAccess(context.Background()); err != nil {
		t.Fatalf("non-GitHub forge should skip the check, got: %v", err)
	}
}

// TestWrapWriteNotFoundAnnotatesNotFound covers the write-404 wrap helper:
// a forges.ErrNotFound on a write surfaces a permission-hint message; any
// other error is returned unchanged.
func TestWrapWriteNotFoundAnnotatesNotFound(t *testing.T) {
	in := forges.ErrNotFound
	out := wrapWriteNotFound(in, "update label \"loop/code\" description")
	if !errors.Is(out, forges.ErrNotFound) {
		t.Fatal("wrap must preserve errors.Is(forges.ErrNotFound)")
	}
	msg := out.Error()
	if !strings.Contains(msg, "lacks write permission") {
		t.Errorf("expected permission hint, got %q", msg)
	}
	if !strings.Contains(msg, "update label") {
		t.Errorf("expected what-failed context, got %q", msg)
	}

	other := errors.New("network blip")
	if !errors.Is(wrapWriteNotFound(other, "x"), other) {
		t.Error("non-NotFound errors should be returned unchanged")
	}
	if wrapWriteNotFound(nil, "x") != nil {
		t.Error("nil should pass through unchanged")
	}
}

// TestCheckRepoWriteAccessCachedReplaysFailure covers the CachedClient
// backstop: an ErrNoWriteAccess verdict is replayed for the backstop window
// instead of every tick hitting the forge again with the same probe.
func TestCheckRepoWriteAccessCachedReplaysFailure(t *testing.T) {
	c, under, _ := cachedTestClient(t)
	under.checkAccessErr = ErrNoWriteAccess
	for i := range 3 {
		err := c.CheckRepoWriteAccess(context.Background())
		if !errors.Is(err, ErrNoWriteAccess) {
			t.Fatalf("iter %d: expected ErrNoWriteAccess, got %v", i, err)
		}
	}
	if under.checkAccessCalls != 1 {
		t.Fatalf("ErrNoWriteAccess should be cached; underlying calls = %d, want 1", under.checkAccessCalls)
	}
}

// TestCheckRepoWriteAccessCachedReplaysSuccess covers the happy path of the
// cache: a nil verdict is also cached, so the per-tick preflight does not
// burn a GET every loop iteration once write access is confirmed.
func TestCheckRepoWriteAccessCachedReplaysSuccess(t *testing.T) {
	c, under, _ := cachedTestClient(t)
	under.checkAccessErr = nil
	for i := range 3 {
		if err := c.CheckRepoWriteAccess(context.Background()); err != nil {
			t.Fatalf("iter %d: %v", i, err)
		}
	}
	if under.checkAccessCalls != 1 {
		t.Fatalf("success verdict should be cached; underlying calls = %d, want 1", under.checkAccessCalls)
	}
}

// TestCheckRepoWriteAccessCachedTransientNotCached covers the transient-error
// path: a probe failure (not ErrNoWriteAccess) must NOT be cached so a
// subsequent tick re-probes immediately rather than waiting out the backstop.
func TestCheckRepoWriteAccessCachedTransientNotCached(t *testing.T) {
	c, under, _ := cachedTestClient(t)
	under.checkAccessErr = errors.New("boom")
	for i := range 3 {
		if err := c.CheckRepoWriteAccess(context.Background()); err == nil {
			t.Fatalf("iter %d: expected error", i)
		}
	}
	if under.checkAccessCalls != 3 {
		t.Fatalf("transient errors must not be cached; underlying calls = %d, want 3", under.checkAccessCalls)
	}
}

// rejectingTracker is a countingTracker that reports a 401 seen since the
// last preflight, the way Client.TakeAuthRejected does.
type rejectingTracker struct {
	*countingTracker
	rejected bool
}

func (r *rejectingTracker) TakeAuthRejected() bool {
	was := r.rejected
	r.rejected = false
	return was
}

// TestCheckRepoWriteAccessCachedBypassedAfter401 covers the 2026-10-31 outage:
// the token died while a success verdict was cached, and every tick failed on
// a generic 401 for 4.5h before the preflight re-probed and raised the
// forge-auth alert. A 401 on any call must make the next preflight re-probe.
func TestCheckRepoWriteAccessCachedBypassedAfter401(t *testing.T) {
	_, _, m := cachedTestClient(t)
	under := &rejectingTracker{countingTracker: newCountingTracker()}
	c := NewCachedClient(under, m)
	if err := c.CheckRepoWriteAccess(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.CheckRepoWriteAccess(context.Background()); err != nil {
		t.Fatal(err)
	}
	if under.checkAccessCalls != 1 {
		t.Fatalf("success verdict should be cached; underlying calls = %d, want 1", under.checkAccessCalls)
	}

	under.rejected = true
	under.checkAccessErr = fmt.Errorf("get repo: %w", ErrForgeAuth)
	if authFail, _ := IsAuthFailure(c.CheckRepoWriteAccess(context.Background())); !authFail {
		t.Fatal("a 401 since the last preflight must re-probe and surface the auth failure")
	}
	if under.checkAccessCalls != 2 {
		t.Fatalf("underlying calls = %d, want 2", under.checkAccessCalls)
	}
}
