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

// TestTransferIssueHappyPath drives the two-step GraphQL transfer: the first
// POST resolves the source issue node ID and the target repo node ID, the
// second runs the transferIssue mutation. The returned URL is the transferred
// issue's new home.
func TestTransferIssueHappyPath(t *testing.T) {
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
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(payload.Query, "transferIssue"):
			// Mutation step.
			if got, want := payload.Variables["issueId"], "ISSUE_NODE"; got != want {
				t.Errorf("mutation issueId = %v, want %v", got, want)
			}
			if got, want := payload.Variables["repoId"], "REPO_NODE"; got != want {
				t.Errorf("mutation repoId = %v, want %v", got, want)
			}
			_, _ = w.Write([]byte(`{"data":{"transferIssue":{"issue":{"number":7,"url":"https://github.com/o/target/issues/7"}}}}`))
		default:
			// Node-ID resolution step.
			if got, want := payload.Variables["num"], float64(3); got != want {
				t.Errorf("resolve num = %v, want %v", got, want)
			}
			if got, want := payload.Variables["towner"], "o"; got != want {
				t.Errorf("resolve towner = %v, want %v", got, want)
			}
			if got, want := payload.Variables["trepo"], "target"; got != want {
				t.Errorf("resolve trepo = %v, want %v", got, want)
			}
			_, _ = w.Write([]byte(`{"data":{"source":{"issue":{"id":"ISSUE_NODE"}},"target":{"id":"REPO_NODE"}}}`))
		}
	}))
	defer srv.Close()

	cli := &Client{
		owner:     "o",
		repo:      "source",
		token:     "fake-token",
		domain:    "github.com",
		forgeType: forges.GitHub,
		apiBase:   srv.URL,
	}
	url, err := cli.TransferIssue(context.Background(), 3, TransferTarget{Domain: "github.com", Owner: "o", Repo: "target"})
	if err != nil {
		t.Fatalf("TransferIssue: %v", err)
	}
	if url != "https://github.com/o/target/issues/7" {
		t.Errorf("new url = %q", url)
	}
	if calls != 2 {
		t.Errorf("want 2 GraphQL POSTs (resolve + mutate); got %d", calls)
	}
}

// TestTransferIssueNonGitHub returns ErrTransferUnsupported without any network
// call so the loop can fall back to a manual-move message.
func TestTransferIssueNonGitHub(t *testing.T) {
	cli := &Client{owner: "o", repo: "r", domain: "gitea.example.com", forgeType: forges.Gitea}
	_, err := cli.TransferIssue(context.Background(), 1, TransferTarget{Domain: "gitea.example.com", Owner: "o", Repo: "target"})
	if !errors.Is(err, ErrTransferUnsupported) {
		t.Fatalf("want ErrTransferUnsupported, got %v", err)
	}
}

// TestTransferIssueMissingSource surfaces a clear error when the source issue's
// node ID cannot be resolved (e.g. wrong number).
func TestTransferIssueMissingSource(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"source":{"issue":null},"target":{"id":"REPO_NODE"}}}`))
	}))
	defer srv.Close()
	cli := &Client{owner: "o", repo: "source", token: "t", domain: "github.com", forgeType: forges.GitHub, apiBase: srv.URL}
	_, err := cli.TransferIssue(context.Background(), 99, TransferTarget{Domain: "github.com", Owner: "o", Repo: "target"})
	if err == nil || !strings.Contains(err.Error(), "source issue") {
		t.Fatalf("want source-issue error, got %v", err)
	}
}

// TestTransferIssueGraphQLError propagates a GraphQL errors[] payload from the
// mutation (e.g. the token lacks write on the target).
func TestTransferIssueGraphQLError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(body), "transferIssue") {
			_, _ = w.Write([]byte(`{"data":{"transferIssue":null},"errors":[{"message":"must have write access"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"source":{"issue":{"id":"I"}},"target":{"id":"R"}}}`))
	}))
	defer srv.Close()
	cli := &Client{owner: "o", repo: "source", token: "t", domain: "github.com", forgeType: forges.GitHub, apiBase: srv.URL}
	_, err := cli.TransferIssue(context.Background(), 3, TransferTarget{Domain: "github.com", Owner: "o", Repo: "target"})
	if err == nil || !strings.Contains(err.Error(), "write access") {
		t.Fatalf("want propagated GraphQL error, got %v", err)
	}
}
