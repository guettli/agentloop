package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	forges "github.com/git-pkgs/forge"
)

// TestTransferIssueUnsupportedForge covers the non-GitHub short-circuit: the
// mutation only exists on GitHub, so every other backend must return
// ErrTransferUnsupported without issuing any request.
func TestTransferIssueUnsupportedForge(t *testing.T) {
	cli := &Client{owner: "o", repo: "r", domain: "gitea.example.com", forgeType: forges.Gitea}
	_, err := cli.TransferIssue(context.Background(), 7, "o", "other")
	if !errors.Is(err, ErrTransferUnsupported) {
		t.Fatalf("want ErrTransferUnsupported, got %v", err)
	}
}

// TestTransferIssueHappyPath drives the two-request GraphQL flow against a
// stub server: the first POST resolves the source-issue and target-repo node
// IDs, the second runs the transferIssue mutation. The returned URL must be
// the one the mutation reports for the transferred issue.
func TestTransferIssueHappyPath(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(b), "transferIssue") {
			_, _ = w.Write([]byte(`{"data":{"transferIssue":{"issue":{"url":"https://github.com/o/dest/issues/42","number":42}}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"source":{"issue":{"id":"ISSUE_NODE"}},"target":{"id":"REPO_NODE"}}}`))
	}))
	defer srv.Close()

	cli := &Client{owner: "o", repo: "src", token: "t", domain: "github.com", forgeType: forges.GitHub, apiBase: srv.URL}
	url, err := cli.TransferIssue(context.Background(), 5, "o", "dest")
	if err != nil {
		t.Fatalf("TransferIssue: %v", err)
	}
	if url != "https://github.com/o/dest/issues/42" {
		t.Fatalf("returned URL = %q, want the mutation's issue URL", url)
	}
	if len(bodies) != 2 {
		t.Fatalf("want 2 GraphQL POSTs (resolve ids, mutate); got %d", len(bodies))
	}
	// The id-resolution query must carry both the source coordinates and the
	// target coordinates so the mutation moves the right issue to the right repo.
	if !strings.Contains(bodies[0], `"number":5`) || !strings.Contains(bodies[0], `"trepo":"dest"`) {
		t.Errorf("id query missing source/target variables: %s", bodies[0])
	}
	// The mutation must reference the node IDs resolved by the first call.
	if !strings.Contains(bodies[1], "ISSUE_NODE") || !strings.Contains(bodies[1], "REPO_NODE") {
		t.Errorf("mutation did not use the resolved node IDs: %s", bodies[1])
	}
}

// TestTransferIssueGraphQLError surfaces a top-level GraphQL error (the shape
// GitHub returns for a permission/scope failure) as a plain error, since a
// GraphQL failure still comes back as HTTP 200.
func TestTransferIssueGraphQLError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":null,"errors":[{"message":"Must have write access to destination repository"}]}`))
	}))
	defer srv.Close()

	cli := &Client{owner: "o", repo: "src", token: "t", domain: "github.com", forgeType: forges.GitHub, apiBase: srv.URL}
	_, err := cli.TransferIssue(context.Background(), 5, "o", "dest")
	if err == nil || !strings.Contains(err.Error(), "write access to destination") {
		t.Fatalf("want GraphQL error surfaced, got %v", err)
	}
}

// TestTransferIssueMissingTarget rejects a resolution that returns no target
// repository node (e.g. the target repo does not exist), so the mutation is
// never attempted with an empty ID.
func TestTransferIssueMissingTarget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"source":{"issue":{"id":"ISSUE_NODE"}},"target":null}}`))
	}))
	defer srv.Close()

	cli := &Client{owner: "o", repo: "src", token: "t", domain: "github.com", forgeType: forges.GitHub, apiBase: srv.URL}
	_, err := cli.TransferIssue(context.Background(), 5, "o", "gone")
	if err == nil || !strings.Contains(err.Error(), "target repository") {
		t.Fatalf("want target-not-found error, got %v", err)
	}
}

// TestGraphQLDoRateLimit confirms the shared GraphQL POST helper degrades a
// 403/429 into a rate-limit error the loop can recognise, matching the batch
// path's behaviour.
func TestGraphQLDoRateLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	cli := &Client{owner: "o", repo: "src", token: "t", domain: "github.com", forgeType: forges.GitHub, apiBase: srv.URL}
	_, err := cli.graphQLDo(context.Background(), "probe", map[string]any{"query": "{ x }"})
	if limited, _, _ := IsRateLimitDetail(err); !limited {
		t.Fatalf("want a rate-limit error from a 403, got %v", err)
	}
}

// ensure the stub payloads are valid JSON documents (guards against a typo in
// the test fixtures masking a real decode bug).
func TestTransferFixturesAreJSON(t *testing.T) {
	for _, s := range []string{
		`{"data":{"source":{"issue":{"id":"ISSUE_NODE"}},"target":{"id":"REPO_NODE"}}}`,
		`{"data":{"transferIssue":{"issue":{"url":"u","number":42}}}}`,
	} {
		var v any
		if err := json.Unmarshal([]byte(s), &v); err != nil {
			t.Fatalf("fixture not valid JSON: %v", err)
		}
	}
}
