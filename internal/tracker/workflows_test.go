package tracker

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	gogithub "github.com/google/go-github/v82/github"
)

// newRerunTestClient builds a Client whose go-github client points at srv, so
// RerunFailedJobs issues its POST against the test server rather than
// api.github.com. domain is "github.com" so isGitHub() lets the call through.
func newRerunTestClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	gc := gogithub.NewClient(nil)
	base, err := url.Parse(srv.URL + "/")
	if err != nil {
		t.Fatalf("parse base URL: %v", err)
	}
	gc.BaseURL = base
	return &Client{owner: "o", repo: "r", domain: "github.com", gh: gc}
}

// TestRerunFailedJobsForbidden verifies that a 403 from the rerun-failed-jobs
// endpoint — the actions:write gap (issue #1239) — is wrapped in the distinct
// ErrRerunForbidden sentinel so the caller can name the missing scope.
func TestRerunFailedJobsForbidden(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"Resource not accessible by integration"}`))
	}))
	defer srv.Close()

	err := newRerunTestClient(t, srv).RerunFailedJobs(context.Background(), 42)
	if err == nil {
		t.Fatal("expected an error on 403")
	}
	if !errors.Is(err, ErrRerunForbidden) {
		t.Fatalf("err = %v, want it to wrap ErrRerunForbidden", err)
	}
	if !IsRerunForbidden(err) {
		t.Fatalf("IsRerunForbidden(%v) = false, want true", err)
	}
	// The wrap must name the repo and run so the log is self-explanatory.
	if got := err.Error(); !contains(got, "o/r") || !contains(got, "42") {
		t.Fatalf("error %q should name the repo and run id", got)
	}
}

// TestRerunFailedJobsNonForbidden verifies that a non-403 refusal (here a 422,
// the shape GitHub returns once the rerun window has expired) keeps the generic
// wrap and does NOT classify as ErrRerunForbidden — otherwise a benign "cannot
// re-run" would masquerade as a permission gap.
func TestRerunFailedJobsNonForbidden(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"message":"Unable to re-run this workflow run because it was created over a month ago"}`))
	}))
	defer srv.Close()

	err := newRerunTestClient(t, srv).RerunFailedJobs(context.Background(), 42)
	if err == nil {
		t.Fatal("expected an error on 422")
	}
	if errors.Is(err, ErrRerunForbidden) {
		t.Fatalf("err = %v, must not classify a 422 as ErrRerunForbidden", err)
	}
	if IsRerunForbidden(err) {
		t.Fatalf("IsRerunForbidden(%v) = true, want false", err)
	}
}

// TestRerunFailedJobsSuccess verifies the happy path: a 201 from the endpoint
// returns nil.
func TestRerunFailedJobsSuccess(t *testing.T) {
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	if err := newRerunTestClient(t, srv).RerunFailedJobs(context.Background(), 42); err != nil {
		t.Fatalf("RerunFailedJobs: %v", err)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %q, want POST", gotMethod)
	}
	if gotPath != "/repos/o/r/actions/runs/42/rerun-failed-jobs" {
		t.Errorf("path = %q, want /repos/o/r/actions/runs/42/rerun-failed-jobs", gotPath)
	}
}

// TestRerunFailedJobsNonGitHub verifies a non-github.com backend short-circuits
// to nil without a network call.
func TestRerunFailedJobsNonGitHub(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer srv.Close()
	cli := newRerunTestClient(t, srv)
	cli.domain = "example.com"
	if err := cli.RerunFailedJobs(context.Background(), 42); err != nil {
		t.Fatalf("RerunFailedJobs: %v", err)
	}
	if called {
		t.Errorf("non-github.com RerunFailedJobs must not issue a request")
	}
}

// contains reports whether s contains sub. A tiny local helper so these tests
// do not depend on strings just for two substring checks.
func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
