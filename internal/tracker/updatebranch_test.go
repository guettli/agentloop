package tracker

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	forges "github.com/git-pkgs/forge"
	gogithub "github.com/google/go-github/v82/github"
)

// TestUpdatePRBranchGitHub covers the issue-#970 forge-side branch update: a
// GitHub client issues PUT .../pulls/{n}/update-branch and treats 202 Accepted
// as success; a non-GitHub client short-circuits to ErrUpdateBranchUnsupported
// without a network call so the caller falls back to the agent path.
func TestUpdatePRBranchGitHub(t *testing.T) {
	var gotPath, gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.Path, r.Method
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"message":"Updating pull request branch."}`))
	}))
	defer srv.Close()
	cli := &Client{owner: "o", repo: "r", token: "fake-token", forgeType: forges.GitHub, apiBase: srv.URL}
	if err := cli.UpdatePRBranch(context.Background(), 7); err != nil {
		t.Fatalf("UpdatePRBranch: %v", err)
	}
	if gotMethod != http.MethodPut {
		t.Errorf("method = %q, want PUT", gotMethod)
	}
	if gotPath != "/repos/o/r/pulls/7/update-branch" {
		t.Errorf("path = %q, want /repos/o/r/pulls/7/update-branch", gotPath)
	}
}

func TestUpdatePRBranchUnsupportedOnNonGitHub(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer srv.Close()
	cli := &Client{owner: "o", repo: "r", token: "fake-token", forgeType: forges.Gitea, apiBase: srv.URL}
	err := cli.UpdatePRBranch(context.Background(), 7)
	if !errors.Is(err, ErrUpdateBranchUnsupported) {
		t.Fatalf("err = %v, want ErrUpdateBranchUnsupported", err)
	}
	if called {
		t.Errorf("non-GitHub UpdatePRBranch must not issue a request")
	}
}

func TestUpdatePRBranchRateLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Reset", "9999999999")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	cli := &Client{owner: "o", repo: "r", token: "fake-token", forgeType: forges.GitHub, apiBase: srv.URL}
	err := cli.UpdatePRBranch(context.Background(), 7)
	if err == nil {
		t.Fatal("expected an error on 403")
	}
	if ok, _, _ := IsRateLimitDetail(err); !ok {
		t.Errorf("IsRateLimitDetail = false, want true; err = %v", err)
	}
}

func TestIsMergeRuleViolation(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"github 405", &gogithub.ErrorResponse{Response: &http.Response{StatusCode: http.StatusMethodNotAllowed}}, true},
		{"github 409 conflict", &gogithub.ErrorResponse{Response: &http.Response{StatusCode: http.StatusConflict}}, false},
		{"forge http 405", &forges.HTTPError{StatusCode: http.StatusMethodNotAllowed}, true},
		{"forge http 500", &forges.HTTPError{StatusCode: http.StatusInternalServerError}, false},
		{"plain text 405 rule", errors.New("PUT .../merge: 405 Repository rule violations found"), true},
		{"unrelated", errors.New("network unreachable"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := IsMergeRuleViolation(c.err); got != c.want {
				t.Errorf("IsMergeRuleViolation(%v) = %v, want %v", c.err, got, c.want)
			}
		})
	}
}

// TestIsRefAlreadyGone covers the #1236 idempotent-delete classifier: GitHub's
// git-refs API answers a delete of an already-removed ref with 422 "Reference
// does not exist", which DeleteBranch folds into forges.ErrNotFound. The match
// is strict — both the 422 status and the message are required so unrelated
// 422s (validation failures, protected-ref refusals) are not swallowed.
func TestIsRefAlreadyGone(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{
			"github 422 reference does not exist",
			&gogithub.ErrorResponse{
				Response: &http.Response{StatusCode: http.StatusUnprocessableEntity},
				Message:  "Reference does not exist",
			},
			true,
		},
		{
			"github 422 unrelated validation",
			&gogithub.ErrorResponse{
				Response: &http.Response{StatusCode: http.StatusUnprocessableEntity},
				Message:  "Validation Failed",
			},
			false,
		},
		{
			"forge http 422 reference does not exist",
			&forges.HTTPError{StatusCode: http.StatusUnprocessableEntity, Body: `{"message":"Reference does not exist"}`},
			true,
		},
		{
			"forge http 422 unrelated body",
			&forges.HTTPError{StatusCode: http.StatusUnprocessableEntity, Body: `{"message":"Protected branch"}`},
			false,
		},
		{"github 404", &gogithub.ErrorResponse{Response: &http.Response{StatusCode: http.StatusNotFound}}, false},
		{"forge http 500", &forges.HTTPError{StatusCode: http.StatusInternalServerError}, false},
		{"plain text 422 reference", errors.New("DELETE .../git/refs: 422 Reference does not exist"), true},
		{"plain text 422 unrelated", errors.New("DELETE .../git/refs: 422 Validation Failed"), false},
		{"unrelated", errors.New("network unreachable"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isRefAlreadyGone(c.err); got != c.want {
				t.Errorf("isRefAlreadyGone(%v) = %v, want %v", c.err, got, c.want)
			}
		})
	}
}
