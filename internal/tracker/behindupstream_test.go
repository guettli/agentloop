package tracker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	gogithub "github.com/google/go-github/v82/github"
)

// newBehindTestClient builds a Client whose go-github client points at srv, so
// BehindUpstream issues its repo-get and commit-compare against the test server
// rather than api.github.com. domain is "github.com" so isGitHub() lets it run.
func newBehindTestClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	gc := gogithub.NewClient(nil)
	base, err := url.Parse(srv.URL + "/")
	if err != nil {
		t.Fatalf("parse base URL: %v", err)
	}
	gc.BaseURL = base
	return &Client{owner: "o", repo: "r", domain: "github.com", gh: gc}
}

// forkRepoJSON is the Repositories.Get body for a fork of upstream/r whose
// default branch is main and whose parent's default branch is main.
const forkRepoJSON = `{"name":"r","fork":true,"default_branch":"main",` +
	`"parent":{"name":"r","default_branch":"main","owner":{"login":"upstream"}}}`

// TestBehindUpstreamDirection is the make-or-break check: it pins that
// BehindUpstream compares base=<parent-owner>:<parent-default> ... head=<fork
// default>, so cmp.GetBehindBy() is "commits the fork trails upstream". If the
// compare direction were ever inverted, the recorded compare path would flip and
// this test would fail.
func TestBehindUpstreamDirection(t *testing.T) {
	var comparePath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.URL.Path == "/repos/o/r":
			_, _ = w.Write([]byte(forkRepoJSON))
		case strings.Contains(req.URL.Path, "/compare/"):
			comparePath = req.URL.Path
			_, _ = w.Write([]byte(`{"behind_by":5,"ahead_by":2,"status":"diverged"}`))
		default:
			t.Errorf("unexpected request path %q", req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	behindBy, isFork, branch, err := newBehindTestClient(t, srv).BehindUpstream(context.Background())
	if err != nil {
		t.Fatalf("BehindUpstream: %v", err)
	}
	if !isFork {
		t.Error("isFork = false, want true for a fork")
	}
	if behindBy != 5 {
		t.Errorf("behindBy = %d, want 5", behindBy)
	}
	if branch != "main" {
		t.Errorf("branch = %q, want fork default %q", branch, "main")
	}
	// base (before ...) is the upstream side, head (after ...) is the fork side.
	if want := "/repos/o/r/compare/upstream:main...main"; comparePath != want {
		t.Errorf("compare path = %q, want %q (base=upstream, head=fork — direction pins behind_by)", comparePath, want)
	}
}

// TestBehindUpstreamNotAFork verifies a non-fork short-circuits before any
// compare call and reports its own default branch with isFork=false.
func TestBehindUpstreamNotAFork(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.Contains(req.URL.Path, "/compare/") {
			t.Errorf("non-fork must not issue a compare call (path %q)", req.URL.Path)
		}
		_, _ = w.Write([]byte(`{"name":"r","fork":false,"default_branch":"trunk"}`))
	}))
	defer srv.Close()

	behindBy, isFork, branch, err := newBehindTestClient(t, srv).BehindUpstream(context.Background())
	if err != nil {
		t.Fatalf("BehindUpstream: %v", err)
	}
	if isFork {
		t.Error("isFork = true, want false for a non-fork")
	}
	if behindBy != 0 {
		t.Errorf("behindBy = %d, want 0", behindBy)
	}
	if branch != "trunk" {
		t.Errorf("branch = %q, want %q", branch, "trunk")
	}
}

// TestBehindUpstreamCompareError verifies a failed compare surfaces the error
// while still reporting isFork=true and the fork branch, so the caller logs a
// real fork with a transient compare failure rather than a silent no-op.
func TestBehindUpstreamCompareError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.Contains(req.URL.Path, "/compare/") {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"boom"}`))
			return
		}
		_, _ = w.Write([]byte(forkRepoJSON))
	}))
	defer srv.Close()

	behindBy, isFork, branch, err := newBehindTestClient(t, srv).BehindUpstream(context.Background())
	if err == nil {
		t.Fatal("expected an error when the compare call fails")
	}
	if !isFork {
		t.Error("isFork = false, want true — the repo is still a fork despite the compare error")
	}
	if branch != "main" {
		t.Errorf("branch = %q, want fork default %q", branch, "main")
	}
	if behindBy != 0 {
		t.Errorf("behindBy = %d, want 0 on error", behindBy)
	}
}

// TestBehindUpstreamNonGitHub verifies a non-GitHub host is a no-op (no HTTP
// calls, isFork=false) so the feature only engages on github.com.
func TestBehindUpstreamNonGitHub(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		t.Errorf("non-GitHub host must issue no API calls (path %q)", req.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	c := newBehindTestClient(t, srv)
	c.domain = "gitea.example.com"
	behindBy, isFork, branch, err := c.BehindUpstream(context.Background())
	if err != nil {
		t.Fatalf("BehindUpstream: %v", err)
	}
	if isFork || behindBy != 0 || branch != "" {
		t.Errorf("non-GitHub = (%d, %v, %q), want (0, false, \"\")", behindBy, isFork, branch)
	}
}
