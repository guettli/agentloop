package tracker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	forges "github.com/git-pkgs/forge"
)

// TestGraphQLMergeable covers the MERGEABLE/CONFLICTING/UNKNOWN translation
// the GraphQL batch path uses to fill PRStatus.Mergeability. The GitHub
// REST path collapses null to false; the GraphQL path returns UNKNOWN
// explicitly, so the mapping must preserve the tri-state.
func TestGraphQLMergeable(t *testing.T) {
	cases := []struct {
		in   string
		want Mergeability
	}{
		{"MERGEABLE", MergeableYes},
		{"CONFLICTING", MergeableNo},
		{"UNKNOWN", MergeableUnknown},
		{"", MergeableUnknown},
		{"mergeable", MergeableYes}, // case-insensitive
		{"weird-value", MergeableUnknown},
	}
	for _, c := range cases {
		if got := graphQLMergeable(c.in); got != c.want {
			t.Errorf("graphQLMergeable(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestGraphQLStatusCheckRollupVerdict covers the rollup-state translation
// the GraphQL batch path uses to fill PRStatus.CIStatus. The precedence
// matches combineCIVerdicts: any failure wins, then any pending, then
// success — and an absent rollup is reported as pending so the gate keeps
// waiting rather than passing prematurely.
func TestGraphQLStatusCheckRollupVerdict(t *testing.T) {
	cases := []struct {
		name string
		pr   *graphQLPullRequest
		want string
	}{
		{"nil pr", nil, CIStatusPending},
		{"no commits", &graphQLPullRequest{}, CIStatusPending},
		{"absent rollup", func() *graphQLPullRequest {
			p := &graphQLPullRequest{}
			p.Commits.Nodes = []struct {
				Commit struct {
					StatusCheckRollup *struct {
						State string `json:"state"`
					} `json:"statusCheckRollup"`
				} `json:"commit"`
			}{{}}
			return p
		}(), CIStatusPending},
		{"success", rollupPR("SUCCESS"), CIStatusSuccess},
		{"failure", rollupPR("FAILURE"), CIStatusFailure},
		{"error", rollupPR("ERROR"), CIStatusFailure},
		{"pending", rollupPR("PENDING"), CIStatusPending},
		{"expected", rollupPR("EXPECTED"), CIStatusPending},
		{"unknown is pending", rollupPR("WHATEVER"), CIStatusPending},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := graphQLStatusCheckRollupVerdict(c.pr); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// rollupPR builds a graphQLPullRequest carrying one head commit with a
// statusCheckRollup of the given state. Verbose because the embedded
// anonymous struct shape forces every field to be named.
func rollupPR(state string) *graphQLPullRequest {
	p := &graphQLPullRequest{}
	roll := &struct {
		State string `json:"state"`
	}{State: state}
	p.Commits.Nodes = []struct {
		Commit struct {
			StatusCheckRollup *struct {
				State string `json:"state"`
			} `json:"statusCheckRollup"`
		} `json:"commit"`
	}{{}}
	p.Commits.Nodes[0].Commit.StatusCheckRollup = roll
	return p
}

// TestBatchPRStatusGraphQLHappyPath drives BatchPRStatus on a GitHub
// forgeType against a stub GraphQL server: one POST per chunk, aliased
// pullRequest selections, and the response is correctly mapped into
// PRStatus entries keyed by number.
func TestBatchPRStatusGraphQLHappyPath(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodPost {
			t.Errorf("method = %q, want POST", r.Method)
		}
		if r.URL.Path != "/graphql" {
			t.Errorf("path = %q, want /graphql", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer fake-token" {
			t.Errorf("Authorization = %q, want %q", got, "Bearer fake-token")
		}
		body, _ := io.ReadAll(r.Body)
		var payload struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if !strings.Contains(payload.Query, "pr11:pullRequest(number:11)") {
			t.Errorf("query missing alias for PR 11: %s", payload.Query)
		}
		if !strings.Contains(payload.Query, "pr22:pullRequest(number:22)") {
			t.Errorf("query missing alias for PR 22: %s", payload.Query)
		}
		if got, want := payload.Variables["owner"], "o"; got != want {
			t.Errorf("variables.owner = %v, want %v", got, want)
		}
		if got, want := payload.Variables["repo"], "r"; got != want {
			t.Errorf("variables.repo = %v, want %v", got, want)
		}
		// Both PRs: 11 is mergeable + CI success; 22 is conflicting + CI failure.
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"data": {
				"repository": {
					"pr11": {
						"number": 11, "state": "OPEN", "merged": false,
						"mergeable": "MERGEABLE", "mergeStateStatus": "BEHIND",
						"baseRefName": "main", "headRefName": "issue-11-x",
						"headRefOid": "sha-11", "url": "http://e/11",
						"updatedAt": "2026-06-29T10:00:00Z",
						"labels": {"nodes":[{"name":"loop/code-done"},{"name":"automerge"}]},
						"commits": {"nodes":[{"commit":{"statusCheckRollup":{"state":"SUCCESS"}}}]}
					},
					"pr22": {
						"number": 22, "state": "OPEN", "merged": false,
						"mergeable": "CONFLICTING",
						"baseRefName": "main", "headRefName": "issue-22-y",
						"headRefOid": "sha-22", "url": "http://e/22",
						"updatedAt": "2026-06-29T11:00:00Z",
						"labels": {"nodes":[]},
						"commits": {"nodes":[{"commit":{"statusCheckRollup":{"state":"FAILURE"}}}]}
					}
				}
			}
		}`))
	}))
	defer srv.Close()
	cli := &Client{
		owner:     "o",
		repo:      "r",
		token:     "fake-token",
		domain:    "github.com",
		forgeType: forges.GitHub,
		apiBase:   srv.URL,
	}
	got, err := cli.BatchPRStatus(context.Background(), []int{11, 22})
	if err != nil {
		t.Fatalf("BatchPRStatus: %v", err)
	}
	if calls != 1 {
		t.Errorf("graphql calls = %d, want 1", calls)
	}
	if len(got) != 2 {
		t.Fatalf("returned %d statuses, want 2", len(got))
	}
	pr11 := got[11]
	if pr11 == nil {
		t.Fatal("PR 11 absent from result")
	}
	if pr11.Mergeability != MergeableYes {
		t.Errorf("PR 11 Mergeability = %q, want %q", pr11.Mergeability, MergeableYes)
	}
	if pr11.MergeStateStatus != MergeStateBehind {
		t.Errorf("PR 11 MergeStateStatus = %q, want %q", pr11.MergeStateStatus, MergeStateBehind)
	}
	if pr11.CIStatus != CIStatusSuccess {
		t.Errorf("PR 11 CIStatus = %q, want %q", pr11.CIStatus, CIStatusSuccess)
	}
	if pr11.HeadSHA != "sha-11" {
		t.Errorf("PR 11 HeadSHA = %q, want %q", pr11.HeadSHA, "sha-11")
	}
	if pr11.Head != "issue-11-x" || pr11.Base != "main" {
		t.Errorf("PR 11 Head/Base = %q/%q, want issue-11-x/main", pr11.Head, pr11.Base)
	}
	if pr11.State != "open" {
		t.Errorf("PR 11 State = %q, want open (lowercased)", pr11.State)
	}
	if want := time.Date(2026, 6, 29, 10, 0, 0, 0, time.UTC); !pr11.UpdatedAt.Equal(want) {
		t.Errorf("PR 11 UpdatedAt = %v, want %v", pr11.UpdatedAt, want)
	}
	if len(pr11.Labels) != 2 || pr11.Labels[0] != "loop/code-done" || pr11.Labels[1] != "automerge" {
		t.Errorf("PR 11 Labels = %v, want [loop/code-done automerge]", pr11.Labels)
	}
	pr22 := got[22]
	if pr22 == nil {
		t.Fatal("PR 22 absent from result")
	}
	if pr22.Mergeability != MergeableNo {
		t.Errorf("PR 22 Mergeability = %q, want %q", pr22.Mergeability, MergeableNo)
	}
	if pr22.CIStatus != CIStatusFailure {
		t.Errorf("PR 22 CIStatus = %q, want %q", pr22.CIStatus, CIStatusFailure)
	}
}

// TestBatchPRStatusGraphQLMergedAndAbsent covers two edge cases the
// GraphQL mapping must preserve: a merged=true response sets State=merged
// even when the GraphQL "state" field is open, and an alias whose value
// is null is simply absent from the returned map (no error) so the
// caller can fall through to its per-PR path.
func TestBatchPRStatusGraphQLMergedAndAbsent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
			"data": {
				"repository": {
					"pr1": {
						"number": 1, "state": "OPEN", "merged": true,
						"mergeable": "UNKNOWN",
						"baseRefName": "main", "headRefName": "x",
						"headRefOid": "abc", "url": "http://e/1",
						"updatedAt": "2026-06-29T12:00:00Z",
						"labels": {"nodes":[]},
						"commits": {"nodes":[]}
					},
					"pr2": null
				}
			}
		}`))
	}))
	defer srv.Close()
	cli := &Client{owner: "o", repo: "r", token: "t", domain: "github.com", forgeType: forges.GitHub, apiBase: srv.URL}
	got, err := cli.BatchPRStatus(context.Background(), []int{1, 2})
	if err != nil {
		t.Fatalf("BatchPRStatus: %v", err)
	}
	if _, ok := got[2]; ok {
		t.Errorf("null alias should be absent from result, got %+v", got[2])
	}
	if got[1] == nil {
		t.Fatal("PR 1 absent from result")
	}
	if got[1].State != "merged" || !got[1].Merged {
		t.Errorf("merged=true should yield State=merged, got %+v", got[1])
	}
	if got[1].Mergeability != MergeableUnknown {
		t.Errorf("mergeable=UNKNOWN should yield MergeableUnknown, got %q", got[1].Mergeability)
	}
	if got[1].CIStatus != CIStatusPending {
		t.Errorf("empty commits should yield pending CIStatus, got %q", got[1].CIStatus)
	}
}

// TestBatchPRStatusChunked covers the > graphQLBatchSize path: the input
// list is split into chunks of graphQLBatchSize so one GraphQL POST never
// carries more aliases than GitHub's node-cost budget tolerates.
func TestBatchPRStatusChunked(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		// Return an empty repository so toStatusMap simply yields nothing —
		// the test cares only about the chunking, not the decoded payload.
		_, _ = w.Write([]byte(`{"data":{"repository":{}}}`))
	}))
	defer srv.Close()
	cli := &Client{owner: "o", repo: "r", token: "t", domain: "github.com", forgeType: forges.GitHub, apiBase: srv.URL}
	nums := make([]int, graphQLBatchSize+5)
	for i := range nums {
		nums[i] = i + 1
	}
	if _, err := cli.BatchPRStatus(context.Background(), nums); err != nil {
		t.Fatalf("BatchPRStatus: %v", err)
	}
	if calls != 2 {
		t.Errorf("chunk count = %d, want 2 (one chunk of %d + one of 5)", calls, graphQLBatchSize)
	}
}

// TestBatchPRStatusNonGitHubFallback verifies that non-GitHub backends
// degrade to an empty map so the loop falls through to its existing
// per-PR primitives. The point of the batch primitive is GitHub-side;
// keeping the fallback a no-op means non-GitHub forges keep paying the
// per-PR cost until each one grows its own batching story.
func TestBatchPRStatusNonGitHubFallback(t *testing.T) {
	cli := &Client{owner: "o", repo: "r", forgeType: forges.Gitea}
	got, err := cli.BatchPRStatus(context.Background(), []int{1, 2, 3})
	if err != nil {
		t.Fatalf("BatchPRStatus: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("non-GitHub fallback returned %d entries, want 0 (caller's per-PR fallback owns this case)", len(got))
	}
}

// TestBatchPRStatusEndpoint covers the enterprise / public-host split in
// graphQLEndpoint: api.github.com/graphql for public, and /api/graphql
// under the bound domain for Enterprise. apiBase wins for tests.
func TestBatchPRStatusEndpoint(t *testing.T) {
	cases := []struct {
		domain, apiBase, want string
	}{
		{"github.com", "", "https://api.github.com/graphql"},
		{"ghe.example.com", "", "https://ghe.example.com/api/graphql"},
		{"ghe.example.com", "http://localhost:8080/api/v3/", "http://localhost:8080/api/v3/graphql"},
	}
	for _, c := range cases {
		cli := &Client{domain: c.domain, apiBase: c.apiBase}
		if got := cli.graphQLEndpoint(); got != c.want {
			t.Errorf("graphQLEndpoint(domain=%q apiBase=%q) = %q, want %q", c.domain, c.apiBase, got, c.want)
		}
	}
}
