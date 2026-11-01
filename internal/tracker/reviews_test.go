package tracker

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	forges "github.com/git-pkgs/forge"
)

// TestListPRReviewFeedbackConditional: both listings are decoded into one
// slice, and a repeat poll of an unchanged PR is a pair of 304s that replay
// the cached result — that is what makes polling every tick free (#1432).
func TestListPRReviewFeedbackConditional(t *testing.T) {
	var full, notModified, userLookups atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			userLookups.Add(1)
			_, _ = w.Write([]byte(`{"login": "Agentloop-Bot"}`))
			return
		}
		if got := r.URL.Query().Get("per_page"); got != "100" {
			t.Errorf("per_page = %q, want 100", got)
		}
		etag := `"` + r.URL.Path + `"`
		if r.Header.Get("If-None-Match") == etag {
			notModified.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		full.Add(1)
		w.Header().Set("ETag", etag)
		switch {
		case strings.HasSuffix(r.URL.Path, "/pulls/7/reviews"):
			_, _ = w.Write([]byte(`[{"id": 900, "state": "CHANGES_REQUESTED", "body": "leaks the token",
				"user": {"login": "guettli"}, "submitted_at": "2026-09-29T13:59:00Z"}]`))
		case strings.HasSuffix(r.URL.Path, "/pulls/7/comments"):
			_, _ = w.Write([]byte(`[{"id": 50, "pull_request_review_id": 900, "body": "hash it", "user": {"login": "guettli"},
				"path": "cache.go", "line": null, "original_line": 12, "created_at": "2026-09-29T13:58:00Z"},
				{"id": 51, "pull_request_review_id": 901, "body": "Fixed in abc", "user": {"login": "agentloop-bot"}}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cli := &Client{owner: "o", repo: "r", token: "t", forgeType: forges.GitHub, apiBase: srv.URL}

	for round := range 2 {
		got, err := cli.ListPRReviewFeedback(context.Background(), 7)
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if len(got) != 3 {
			t.Fatalf("round %d: got %d items, want 3: %+v", round, len(got), got)
		}
		rv, cm, own := got[0], got[1], got[2]
		if rv.Kind != ReviewKindReview || rv.ID != 900 || rv.State != ReviewStateChangesRequested ||
			rv.Author != "guettli" || rv.Body != "leaks the token" || rv.SubmittedAt.IsZero() || rv.FromSelf {
			t.Errorf("round %d: review = %+v", round, rv)
		}
		if cm.Kind != ReviewKindComment || cm.ID != 50 || cm.ReviewID != 900 || cm.Path != "cache.go" || cm.Line != 12 || cm.FromSelf {
			t.Errorf("round %d: inline comment = %+v (outdated line falls back to original_line)", round, cm)
		}
		if !own.FromSelf {
			t.Errorf("round %d: the token owner's own reply must be FromSelf: %+v", round, own)
		}
	}
	if full.Load() != 2 || notModified.Load() != 2 {
		t.Fatalf("requests: %d full, %d not-modified; want 2 and 2", full.Load(), notModified.Load())
	}
	// A fresh Client for the same repo (the scheduler builds one per tick)
	// still gets the 304s and the cached login.
	again := &Client{owner: "o", repo: "r", token: "t", forgeType: forges.GitHub, apiBase: srv.URL}
	if _, err := again.ListPRReviewFeedback(context.Background(), 7); err != nil {
		t.Fatal(err)
	}
	if full.Load() != 2 || notModified.Load() != 4 || userLookups.Load() != 1 {
		t.Fatalf("after rebuild: %d full, %d not-modified, %d /user; want 2, 4, 1",
			full.Load(), notModified.Load(), userLookups.Load())
	}
}

// TestListPRReviewFeedbackFullPageNotCached: a listing that fills a page is
// paged through and never served from the ETag cache, because the first
// page's ETag does not change when a later page does.
func TestListPRReviewFeedbackFullPageNotCached(t *testing.T) {
	var conditional atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			_, _ = w.Write([]byte(`{"login": "bot"}`))
			return
		}
		if r.Header.Get("If-None-Match") != "" {
			conditional.Add(1)
		}
		w.Header().Set("ETag", `"same"`)
		if strings.HasSuffix(r.URL.Path, "/comments") {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		n := 1
		if r.URL.Query().Get("page") == "1" {
			n = reviewPageSize
		}
		items := make([]string, n)
		for i := range items {
			items[i] = fmt.Sprintf(`{"id": %d, "state": "COMMENTED", "body": "b", "user": {"login": "u"}}`, i+1)
		}
		_, _ = w.Write([]byte("[" + strings.Join(items, ",") + "]"))
	}))
	defer srv.Close()
	cli := &Client{owner: "o", repo: "r", token: "t", forgeType: forges.GitHub, apiBase: srv.URL}

	for round := range 2 {
		got, err := cli.ListPRReviewFeedback(context.Background(), 7)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != reviewPageSize+1 {
			t.Fatalf("round %d: got %d reviews, want %d", round, len(got), reviewPageSize+1)
		}
	}
	// Only the single-page comments listing may go conditional.
	if c := conditional.Load(); c != 1 {
		t.Fatalf("conditional requests = %d, want 1 (the comments listing only)", c)
	}
}

func TestListPRReviewFeedbackUnauthorized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	cli := &Client{owner: "o", repo: "r", token: "t", forgeType: forges.GitHub, apiBase: srv.URL}
	_, err := cli.ListPRReviewFeedback(context.Background(), 7)
	if authFail, _ := IsAuthFailure(err); !authFail {
		t.Fatalf("a 401 must classify as an auth failure, got %v", err)
	}
}

// TestListPRReviewFeedbackSkipsOtherForges: the forge library's GitLab and
// Bitbucket "reviews" carry no ID or body, so those forges are not polled.
func TestListPRReviewFeedbackSkipsOtherForges(t *testing.T) {
	cli := &Client{owner: "o", repo: "r", forgeType: forges.GitLab}
	got, err := cli.ListPRReviewFeedback(context.Background(), 7)
	if err != nil || got != nil {
		t.Fatalf("got (%v, %v), want (nil, nil) without a request", got, err)
	}
}

// TestSelfLoginFailureIsCached: a token that cannot call /user (Actions or App
// installation tokens answer 403) must not cost a failing request per poll.
func TestSelfLoginFailureIsCached(t *testing.T) {
	var lookups atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			lookups.Add(1)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()
	cli := &Client{owner: "o", repo: "r", token: "installation", forgeType: forges.GitHub, apiBase: srv.URL}
	for range 3 {
		if _, err := cli.ListPRReviewFeedback(context.Background(), 7); err != nil {
			t.Fatal(err)
		}
	}
	if got := lookups.Load(); got != 1 {
		t.Fatalf("/user lookups = %d, want 1", got)
	}
}
