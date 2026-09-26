package tracker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// syncOpts configures the modelled GitHub server for a SyncUpstream test.
type syncOpts struct {
	mergeStatus int    // 201 merged, 409 conflict, 204 up-to-date
	openPRs     string // JSON body the pulls-list returns
	refExists   bool   // true: GET git/ref → 200 (UpdateRef path); false: 404 (CreateRef path)
}

// syncServer models the GitHub endpoints SyncUpstream touches, recording the
// method+path of every request in *hits and the decoded merge request body in
// *mergeBody (when non-nil).
func syncServer(t *testing.T, o syncOpts, hits *[]string, mergeBody *map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		*hits = append(*hits, req.Method+" "+req.URL.Path)
		p := req.URL.Path
		switch {
		case req.Method == http.MethodGet && p == "/repos/o/r":
			_, _ = w.Write([]byte(forkRepoJSON))
		case req.Method == http.MethodGet && p == "/repos/o/r/pulls":
			_, _ = w.Write([]byte(o.openPRs))
		case req.Method == http.MethodGet && p == "/repos/o/r/branches/main":
			_, _ = w.Write([]byte(`{"name":"main","commit":{"sha":"forksha"}}`))
		case req.Method == http.MethodGet && p == "/repos/upstream/r/branches/main":
			_, _ = w.Write([]byte(`{"name":"main","commit":{"sha":"upsha"}}`))
		case req.Method == http.MethodGet && strings.HasPrefix(p, "/repos/o/r/git/ref/"):
			if o.refExists {
				_, _ = w.Write([]byte(`{"ref":"refs/heads/agentloop/sync-upstream","object":{"sha":"oldsha"}}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		case req.Method == http.MethodPost && p == "/repos/o/r/git/refs": // CreateRef
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"ref":"refs/heads/agentloop/sync-upstream","object":{"sha":"forksha"}}`))
		case req.Method == http.MethodPatch && strings.HasPrefix(p, "/repos/o/r/git/refs/"): // UpdateRef
			_, _ = w.Write([]byte(`{"ref":"refs/heads/agentloop/sync-upstream","object":{"sha":"forksha"}}`))
		case req.Method == http.MethodDelete && strings.HasPrefix(p, "/repos/o/r/git/refs/"):
			w.WriteHeader(http.StatusNoContent)
		case req.Method == http.MethodPost && p == "/repos/o/r/merges":
			if mergeBody != nil {
				b, _ := io.ReadAll(req.Body)
				_ = json.Unmarshal(b, mergeBody)
			}
			switch o.mergeStatus {
			case http.StatusConflict:
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"message":"Merge conflict"}`))
			case http.StatusNoContent:
				w.WriteHeader(http.StatusNoContent)
			default:
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"sha":"mergesha"}`))
			}
		case req.Method == http.MethodPost && p == "/repos/o/r/pulls":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"number":42}`))
		case req.Method == http.MethodPost && strings.HasSuffix(p, "/labels"):
			_, _ = w.Write([]byte(`[{"name":"automerge"},{"name":"upstream-sync"}]`))
		default:
			t.Errorf("unexpected request %s %s", req.Method, p)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
}

func hitsContain(hits []string, want string) bool {
	for _, h := range hits {
		if h == want {
			return true
		}
	}
	return false
}

// TestSyncUpstreamCleanMerge is the happy path and pins the make-or-break merge
// DIRECTION: base is the fork's sync branch, head is the UPSTREAM head SHA, so
// upstream is merged into the fork (not the reverse). A swapped Base/Head would
// still return 201 here, so the body assertions are what actually guard it.
func TestSyncUpstreamCleanMerge(t *testing.T) {
	var hits []string
	var mergeBody map[string]any
	srv := syncServer(t, syncOpts{mergeStatus: http.StatusCreated, openPRs: `[]`}, &hits, &mergeBody)
	defer srv.Close()

	res, err := newBehindTestClient(t, srv).SyncUpstream(context.Background(), []string{"automerge", "upstream-sync"})
	if err != nil {
		t.Fatalf("SyncUpstream: %v", err)
	}
	if !res.Created || res.PRNumber != 42 || res.Conflict || res.Branch != "main" {
		t.Fatalf("res = %+v, want Created PR #42 on main, no conflict", res)
	}
	if got := mergeBody["base"]; got != "agentloop/sync-upstream" {
		t.Errorf("merge base = %v, want the fork sync branch (upstream merges INTO it)", got)
	}
	if got := mergeBody["head"]; got != "upsha" {
		t.Errorf("merge head = %v, want the upstream head SHA (direction: upstream -> fork)", got)
	}
	for _, want := range []string{
		"GET /repos/upstream/r/branches/main", // resolves the upstream head
		"POST /repos/o/r/merges",              // merge attempted
		"POST /repos/o/r/pulls",               // PR opened
		"POST /repos/o/r/issues/42/labels",    // labelled
	} {
		if !hitsContain(hits, want) {
			t.Errorf("missing API call %q; hits=%v", want, hits)
		}
	}
}

// TestSyncUpstreamExistingBranch exercises the UpdateRef (force) path: the sync
// branch already exists (no open PR), so it is force-reset rather than created.
func TestSyncUpstreamExistingBranch(t *testing.T) {
	var hits []string
	srv := syncServer(t, syncOpts{mergeStatus: http.StatusCreated, openPRs: `[]`, refExists: true}, &hits, nil)
	defer srv.Close()

	res, err := newBehindTestClient(t, srv).SyncUpstream(context.Background(), nil)
	if err != nil {
		t.Fatalf("SyncUpstream: %v", err)
	}
	if !res.Created || res.PRNumber != 42 {
		t.Fatalf("res = %+v, want Created PR #42", res)
	}
	if !hitsContain(hits, "PATCH /repos/o/r/git/refs/heads/agentloop/sync-upstream") {
		t.Errorf("existing branch must be force-updated (PATCH), not created; hits=%v", hits)
	}
	if hitsContain(hits, "POST /repos/o/r/git/refs") {
		t.Errorf("must not CreateRef when the branch already exists; hits=%v", hits)
	}
}

// TestSyncUpstreamUpToDate: a 204 from the merge (nothing to merge) opens no PR
// and cleans up the branch.
func TestSyncUpstreamUpToDate(t *testing.T) {
	var hits []string
	srv := syncServer(t, syncOpts{mergeStatus: http.StatusNoContent, openPRs: `[]`}, &hits, nil)
	defer srv.Close()

	res, err := newBehindTestClient(t, srv).SyncUpstream(context.Background(), []string{"automerge"})
	if err != nil {
		t.Fatalf("SyncUpstream: %v", err)
	}
	if res.PRNumber != 0 || res.Created || res.Conflict {
		t.Fatalf("204 must be a no-op, got %+v", res)
	}
	if hitsContain(hits, "POST /repos/o/r/pulls") {
		t.Error("204 must not open a PR")
	}
	if !hitsContain(hits, "DELETE /repos/o/r/git/refs/heads/agentloop/sync-upstream") {
		t.Errorf("204 must clean up the sync branch; hits=%v", hits)
	}
}

// TestSyncUpstreamConflict: a 409 merge yields Conflict (no PR) and deletes the
// sync branch rather than leaving it dangling.
func TestSyncUpstreamConflict(t *testing.T) {
	var hits []string
	srv := syncServer(t, syncOpts{mergeStatus: http.StatusConflict, openPRs: `[]`}, &hits, nil)
	defer srv.Close()

	res, err := newBehindTestClient(t, srv).SyncUpstream(context.Background(), []string{"automerge"})
	if err != nil {
		t.Fatalf("SyncUpstream: %v", err)
	}
	if !res.Conflict || res.PRNumber != 0 || res.Created {
		t.Fatalf("a 409 merge must report Conflict with no PR, got %+v", res)
	}
	if hitsContain(hits, "POST /repos/o/r/pulls") {
		t.Error("no PR must be created on conflict")
	}
	if !hitsContain(hits, "DELETE /repos/o/r/git/refs/heads/agentloop/sync-upstream") {
		t.Errorf("conflict must delete the sync branch; hits=%v", hits)
	}
}

// TestSyncUpstreamReusesOpenPR: an already-open sync PR is returned as-is, with no
// merge/branch/PR writes — but its labels are re-applied so a PR left unlabelled
// by an earlier failed create heals itself.
func TestSyncUpstreamReusesOpenPR(t *testing.T) {
	var hits []string
	srv := syncServer(t, syncOpts{mergeStatus: http.StatusCreated, openPRs: `[{"number":7}]`}, &hits, nil)
	defer srv.Close()

	res, err := newBehindTestClient(t, srv).SyncUpstream(context.Background(), []string{"automerge"})
	if err != nil {
		t.Fatalf("SyncUpstream: %v", err)
	}
	if res.PRNumber != 7 || res.Created {
		t.Fatalf("res = %+v, want existing PR #7, Created=false", res)
	}
	if hitsContain(hits, "POST /repos/o/r/merges") || hitsContain(hits, "POST /repos/o/r/pulls") {
		t.Errorf("an open sync PR must short-circuit before merge/create; hits=%v", hits)
	}
	if !hitsContain(hits, "POST /repos/o/r/issues/7/labels") {
		t.Errorf("reuse must re-apply labels (self-heal); hits=%v", hits)
	}
}

// TestSyncUpstreamNotAFork: a non-fork is a no-op with no writes.
func TestSyncUpstreamNotAFork(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/repos/o/r" {
			_, _ = w.Write([]byte(`{"name":"r","fork":false,"default_branch":"main"}`))
			return
		}
		t.Errorf("non-fork must issue no further calls, got %s %s", req.Method, req.URL.Path)
	}))
	defer srv.Close()

	res, err := newBehindTestClient(t, srv).SyncUpstream(context.Background(), []string{"automerge"})
	if err != nil {
		t.Fatalf("SyncUpstream: %v", err)
	}
	if res.PRNumber != 0 || res.Created || res.Conflict {
		t.Errorf("non-fork must be a zero no-op, got %+v", res)
	}
}
