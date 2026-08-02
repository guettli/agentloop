package tracker

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	forges "github.com/git-pkgs/forge"
)

func TestNewRejectsEmptyURL(t *testing.T) {
	// ParseRepoURL fails before any network access for an empty URL.
	if _, err := New(context.Background(), ""); err == nil {
		t.Fatal("expected error for empty repo URL")
	}
}

func TestTruncateLabelDescription(t *testing.T) {
	short := "fits within the cap"
	if got := TruncateLabelDescription(short); got != short {
		t.Errorf("short string was modified: %q", got)
	}
	long := strings.Repeat("x", MaxLabelDescriptionLen+50)
	got := TruncateLabelDescription(long)
	if len(got) > MaxLabelDescriptionLen {
		t.Errorf("len = %d, want <= %d", len(got), MaxLabelDescriptionLen)
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("truncated description should end with an ellipsis, got %q", got)
	}
}

func TestWorkflowRunVerdict(t *testing.T) {
	cases := []struct {
		status, conclusion, want string
	}{
		{"queued", "", CIStatusPending},
		{"in_progress", "", CIStatusPending},
		{"completed", "success", CIStatusSuccess},
		{"completed", "skipped", CIStatusSuccess},
		{"completed", "neutral", CIStatusSuccess},
		{"completed", "failure", CIStatusFailure},
		{"completed", "cancelled", CIStatusFailure},
		{"completed", "timed_out", CIStatusFailure},
		{"completed", "action_required", CIStatusFailure},
		{"completed", "startup_failure", CIStatusFailure},
		{"completed", "", CIStatusPending},
	}
	for _, c := range cases {
		if got := workflowRunVerdict(c.status, c.conclusion); got != c.want {
			t.Errorf("workflowRunVerdict(%q,%q) = %q, want %q", c.status, c.conclusion, got, c.want)
		}
	}
}

func TestCommitStatusVerdict(t *testing.T) {
	cases := []struct{ state, want string }{
		{"success", CIStatusSuccess},
		{"failure", CIStatusFailure},
		{"error", CIStatusFailure},
		{"pending", CIStatusPending},
		{"", CIStatusPending},
	}
	for _, c := range cases {
		if got := commitStatusVerdict(c.state); got != c.want {
			t.Errorf("commitStatusVerdict(%q) = %q, want %q", c.state, got, c.want)
		}
	}
}

func TestCombineCIVerdicts(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want string
	}{
		{"no signals is pending", nil, CIStatusPending},
		{"all success", []string{CIStatusSuccess, CIStatusSuccess}, CIStatusSuccess},
		{"any failure wins", []string{CIStatusSuccess, CIStatusFailure, CIStatusPending}, CIStatusFailure},
		{"pending over success", []string{CIStatusSuccess, CIStatusPending}, CIStatusPending},
		// Regression: a GitHub Actions failure must win even though the legacy
		// commit-status API reports nothing (the bug behind issue #111).
		{"actions failure with empty status", []string{CIStatusFailure}, CIStatusFailure},
	}
	for _, c := range cases {
		if got := combineCIVerdicts(c.in); got != c.want {
			t.Errorf("%s: combineCIVerdicts(%v) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
}

// TestGithubMergeabilityTriState covers the GitHub PR-detail decode path that
// distinguishes "not yet computed" (mergeable: null) from "definitely not
// mergeable" (mergeable: false) — the bug behind issue #218. The forge
// library's PullRequest.Mergeable bool collapses null to false, so we read
// the raw API response ourselves to preserve the distinction.
func TestGithubMergeabilityTriState(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		code      int
		want      Mergeability
		wantState string
		ok        bool
	}{
		{"null is unknown", `{"mergeable": null}`, http.StatusOK, MergeableUnknown, "", true},
		{"missing is unknown", `{}`, http.StatusOK, MergeableUnknown, "", true},
		{"true is yes", `{"mergeable": true}`, http.StatusOK, MergeableYes, "", true},
		{"false is no", `{"mergeable": false}`, http.StatusOK, MergeableNo, "", true},
		{"behind is yes + BEHIND", `{"mergeable": true, "mergeable_state": "behind"}`, http.StatusOK, MergeableYes, MergeStateBehind, true},
		{"clean is yes + CLEAN", `{"mergeable": true, "mergeable_state": "clean"}`, http.StatusOK, MergeableYes, "CLEAN", true},
		{"non-200 falls back", `{}`, http.StatusInternalServerError, "", "", false},
		{"bad json falls back", `not json`, http.StatusOK, "", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got, want := r.URL.Path, "/repos/o/r/pulls/7"; got != want {
					t.Errorf("URL path = %q, want %q", got, want)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer fake-token" {
					t.Errorf("Authorization = %q, want %q", got, "Bearer fake-token")
				}
				w.WriteHeader(c.code)
				_, _ = w.Write([]byte(c.body))
			}))
			defer srv.Close()
			cli := &Client{
				owner:     "o",
				repo:      "r",
				token:     "fake-token",
				forgeType: forges.GitHub,
				apiBase:   srv.URL,
			}
			got, state, ok := cli.githubMergeInfo(context.Background(), 7)
			if ok != c.ok {
				t.Fatalf("ok = %v, want %v", ok, c.ok)
			}
			if got != c.want {
				t.Errorf("Mergeability = %q, want %q", got, c.want)
			}
			if state != c.wantState {
				t.Errorf("MergeStateStatus = %q, want %q", state, c.wantState)
			}
		})
	}
}

// TestGithubBranchSHASingleRequest covers the issue-#296 fix: branchSHA must
// hit the single-branch endpoint, not page through the full branch list.
func TestGithubBranchSHASingleRequest(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if got, want := r.URL.Path, "/repos/o/r/branches/issue-1-foo"; got != want {
			t.Errorf("URL path = %q, want %q", got, want)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer fake-token" {
			t.Errorf("Authorization = %q, want %q", got, "Bearer fake-token")
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"name":"issue-1-foo","commit":{"sha":"deadbeef"}}`))
	}))
	defer srv.Close()
	cli := &Client{
		owner:     "o",
		repo:      "r",
		token:     "fake-token",
		forgeType: forges.GitHub,
		apiBase:   srv.URL,
	}
	sha, err := cli.branchSHA(context.Background(), "issue-1-foo")
	if err != nil {
		t.Fatalf("branchSHA: %v", err)
	}
	if sha != "deadbeef" {
		t.Errorf("sha = %q, want %q", sha, "deadbeef")
	}
	if calls != 1 {
		t.Errorf("branchSHA made %d HTTP calls, want exactly 1 (no pagination)", calls)
	}
}

// TestGithubBranchSHARateLimit covers the integration between branchSHA and
// IsRateLimitDetail: a 403 rate-limit response on the single-branch endpoint
// must produce an error that IsRateLimitDetail recognises so callers can
// degrade to "wait next tick" instead of failing the tick.
func TestGithubBranchSHARateLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Mimic GitHub's primary rate-limit response shape.
		reset := time.Now().Add(27 * time.Second).Unix()
		w.Header().Set("X-RateLimit-Reset", fmt.Sprintf("%d", reset))
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
	}))
	defer srv.Close()
	cli := &Client{
		owner:     "o",
		repo:      "r",
		token:     "fake-token",
		forgeType: forges.GitHub,
		apiBase:   srv.URL,
	}
	_, err := cli.branchSHA(context.Background(), "issue-1-foo")
	if err == nil {
		t.Fatal("expected error on 403 rate-limit response")
	}
	if ok, _, _ := IsRateLimitDetail(err); !ok {
		t.Errorf("IsRateLimitDetail(branchSHA err) = false; err = %v", err)
	}
}

func TestNewRequiresToken(t *testing.T) {
	t.Setenv("FORGE_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // no forge config present
	_, err := New(context.Background(), "https://github.com/o/r")
	if err == nil {
		t.Fatal("expected error when no token is configured")
	}
}
