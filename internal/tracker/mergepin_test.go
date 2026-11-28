package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/forgemirror"
)

// pinnedServer records the merge request and answers with status. A GET of
// the PR (the 409 follow-up) reports head liveHead.
func pinnedServer(t *testing.T, wantMethod, wantPath string, status int, got *map[string]string, liveHead ...string) *httptest.Server {
	t.Helper()
	head := "moved999"
	if len(liveHead) > 0 {
		head = liveHead[0]
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7" {
			_, _ = w.Write([]byte(`{"number":7,"head":{"sha":"` + head + `"}}`))
			return
		}
		if r.Method != wantMethod || r.URL.Path != wantPath {
			t.Errorf("request %s %s, want %s %s", r.Method, r.URL.Path, wantMethod, wantPath)
		}
		_ = json.NewDecoder(r.Body).Decode(got)
		w.WriteHeader(status)
	}))
}

// TestMergePRConflict409IsNotHeadMoved: Gitea answers 409 for a merge
// conflict too. When the PR head still is the pinned SHA, the 409 is the
// forge's error, not ErrMergeHeadMoved — or a conflicted PR would stall
// silently forever.
func TestMergePRConflict409IsNotHeadMoved(t *testing.T) {
	var body map[string]string
	srv := pinnedServer(t, http.MethodPost, "/repos/o/r/pulls/7/merge", http.StatusConflict, &body, "abc123")
	defer srv.Close()
	cli := &Client{owner: "o", repo: "r", token: "t", domain: "git.example", forgeType: forges.Gitea, apiBase: srv.URL}
	err := cli.MergePR(context.Background(), 7, "squash", "abc123")
	if err == nil || errors.Is(err, ErrMergeHeadMoved) {
		t.Fatalf("err = %v, want the forge's 409 error, not head-moved", err)
	}
	var httpErr *forges.HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusConflict {
		t.Fatalf("err = %v, want *forges.HTTPError 409", err)
	}
}

// TestMergePRPinnedGitHub: a pinned merge sends the expected head SHA; a 409
// (head moved) is ErrMergeHeadMoved, and a 405 is still a rule violation.
func TestMergePRPinnedGitHub(t *testing.T) {
	for _, c := range []struct {
		status    int
		wantErr   error
		wantRule  bool
		wantNoErr bool
	}{
		{status: http.StatusOK, wantNoErr: true},
		{status: http.StatusConflict, wantErr: ErrMergeHeadMoved},
		{status: http.StatusMethodNotAllowed, wantRule: true},
	} {
		var body map[string]string
		srv := pinnedServer(t, http.MethodPut, "/repos/o/r/pulls/7/merge", c.status, &body)
		cli := &Client{owner: "o", repo: "r", token: "t", domain: "github.com", forgeType: forges.GitHub, apiBase: srv.URL}
		err := cli.MergePR(context.Background(), 7, "squash", "abc123")
		srv.Close()
		if body["sha"] != "abc123" || body["merge_method"] != "squash" {
			t.Errorf("status %d: request body = %v, want sha+merge_method", c.status, body)
		}
		switch {
		case c.wantNoErr && err != nil:
			t.Errorf("status %d: err = %v, want nil", c.status, err)
		case c.wantErr != nil && !errors.Is(err, c.wantErr):
			t.Errorf("status %d: err = %v, want %v", c.status, err, c.wantErr)
		case c.wantRule && !IsMergeRuleViolation(err):
			t.Errorf("status %d: err = %v, want a merge rule violation", c.status, err)
		}
	}
}

// TestMergePRPinnedGitea: Gitea/Forgejo get head_commit_id, and 409 is a moved
// head.
func TestMergePRPinnedGitea(t *testing.T) {
	var body map[string]string
	srv := pinnedServer(t, http.MethodPost, "/repos/o/r/pulls/7/merge", http.StatusConflict, &body)
	defer srv.Close()
	cli := &Client{owner: "o", repo: "r", token: "t", domain: "git.example", forgeType: forges.Forgejo, apiBase: srv.URL}
	err := cli.MergePR(context.Background(), 7, "squash", "abc123")
	if !errors.Is(err, ErrMergeHeadMoved) {
		t.Fatalf("err = %v, want ErrMergeHeadMoved", err)
	}
	if body["head_commit_id"] != "abc123" || body["Do"] != "squash" {
		t.Fatalf("request body = %v, want Do+head_commit_id", body)
	}
}

// TestCachedMergeHeadMovedMarksDirty: a refused pinned merge leaves the mirror
// row open and marks it for a refetch, since its head is stale.
func TestCachedMergeHeadMovedMarksDirty(t *testing.T) {
	c, under, m := cachedTestClient(t)
	_, _ = m.UpsertPR(forgemirror.PRRow{Number: 7, State: "open", HeadBranch: "issue-1-x", HeadSHA: "old"})
	c.under = &headMovedTracker{countingTracker: under}
	err := c.MergePR(context.Background(), 7, "squash", "old")
	if !errors.Is(err, ErrMergeHeadMoved) {
		t.Fatalf("err = %v", err)
	}
	if row, _ := m.GetPR(7); row.State != "open" {
		t.Fatalf("state = %q, want open after a refused merge", row.State)
	}
	if dirty, _ := m.IsDirty(forgemirror.PRKey(7)); !dirty {
		t.Fatal("a moved head should mark the PR dirty")
	}
}

type headMovedTracker struct{ *countingTracker }

func (headMovedTracker) MergePR(context.Context, int, string, string) error {
	return ErrMergeHeadMoved
}

// TestIsAncestor covers both compare flavours.
func TestIsAncestor(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/compare/a...b":
			_, _ = w.Write([]byte(`{"status":"ahead","total_commits":2}`))
		case "/repos/o/r/compare/a...c":
			_, _ = w.Write([]byte(`{"status":"diverged","total_commits":1}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer gh.Close()
	cli := &Client{owner: "o", repo: "r", forgeType: forges.GitHub, apiBase: gh.URL}
	if ok, err := cli.IsAncestor(context.Background(), "a", "b"); err != nil || !ok {
		t.Errorf("github ahead: %v %v, want true", ok, err)
	}
	if ok, _ := cli.IsAncestor(context.Background(), "a", "c"); ok {
		t.Error("github diverged must not count as ancestor")
	}
	if _, err := cli.IsAncestor(context.Background(), "a", "zz"); err == nil {
		t.Error("a 404 must be an error, not a yes")
	}

	gt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Gitea: compare head...ancestor lists ancestor's commits head lacks.
		switch r.URL.Path {
		case "/repos/o/r/compare/b...a":
			_, _ = w.Write([]byte(`{"total_commits":0,"commits":[]}`))
		case "/repos/o/r/compare/c...a":
			_, _ = w.Write([]byte(`{"total_commits":1,"commits":[{}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer gt.Close()
	cli = &Client{owner: "o", repo: "r", forgeType: forges.Gitea, apiBase: gt.URL}
	if ok, err := cli.IsAncestor(context.Background(), "a", "b"); err != nil || !ok {
		t.Errorf("gitea contained: %v %v, want true", ok, err)
	}
	if ok, _ := cli.IsAncestor(context.Background(), "a", "c"); ok {
		t.Error("gitea: a commit head lacks must not count as ancestor")
	}
}

// TestCachedFindPRBackfillsStrangerAuthors: an author-less row from before
// schema v8 is filled in from the cached listing — the stranger's row too — so
// it stops forcing a live lookup, and the allowlisted PR is served.
func TestCachedFindPRBackfillsStrangerAuthors(t *testing.T) {
	c, under, m := cachedTestClient(t)
	_, _ = m.UpsertPR(forgemirror.PRRow{Number: 3, State: "open", HeadBranch: "issue-42-evil", HeadSHA: "s3"})
	_, _ = m.UpsertPR(forgemirror.PRRow{Number: 7, State: "open", HeadBranch: "issue-42-real", HeadSHA: "s7"})
	under.openPRs = []PR{
		{Number: 3, Head: "issue-42-evil", Author: "mallory"},
		{Number: 7, Head: "issue-42-real", Author: "alice"},
	}
	got, err := c.FindPRByBranchPrefix(context.Background(), "issue-42-", onlyAlice)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Number != 7 {
		t.Fatalf("got %+v, want #7 served from the backfilled mirror", got)
	}
	if row, _ := m.GetPR(3); row.Author != "mallory" {
		t.Fatalf("stranger row author = %q, want backfilled mallory", row.Author)
	}
}
