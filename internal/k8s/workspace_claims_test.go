package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeClaimAPI serves SandboxClaims (create, list by label selector, get,
// delete) and one SandboxTemplate, and records requests.
type fakeClaimAPI struct {
	mu       sync.Mutex
	claims   map[string]map[string]any
	template map[string]any
	requests []string
	selector string
	pods     map[string]map[string]any
}

const testClaims = "/apis/extensions.agents.x-k8s.io/v1beta1/namespaces/agentloop/sandboxclaims"

func (f *fakeClaimAPI) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)
		notFound := func() {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"kind":"Status","code":404,"reason":"NotFound"}`))
		}
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/namespaces/agentloop/pods/"):
			p, ok := f.pods[strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/agentloop/pods/")]
			if !ok {
				notFound()
				return
			}
			_ = json.NewEncoder(w).Encode(p)
		case strings.Contains(r.URL.Path, "/sandboxtemplates/"):
			if f.template == nil {
				notFound()
				return
			}
			_ = json.NewEncoder(w).Encode(f.template)
		case r.URL.Path == testClaims && r.Method == http.MethodPost:
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("decode claim: %v", err)
			}
			body["metadata"].(map[string]any)["creationTimestamp"] = "2026-11-16T20:00:00Z"
			f.claims[body["metadata"].(map[string]any)["name"].(string)] = body
			_ = json.NewEncoder(w).Encode(body)
		case r.URL.Path == testClaims && r.Method == http.MethodGet:
			f.selector = r.URL.Query().Get("labelSelector")
			var items []any
			for _, c := range f.claims {
				items = append(items, c)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
		case strings.HasPrefix(r.URL.Path, testClaims+"/"):
			name := strings.TrimPrefix(r.URL.Path, testClaims+"/")
			c, ok := f.claims[name]
			if !ok {
				notFound()
				return
			}
			if r.Method == http.MethodDelete {
				delete(f.claims, name)
			}
			_ = json.NewEncoder(w).Encode(c)
		default:
			notFound()
		}
	}
}

func newFakeClaimAPI(t *testing.T, withClone bool) (*fakeClaimAPI, *Client) {
	t.Helper()
	inits := []any{map[string]any{"name": "prep-data"}}
	if withClone {
		inits = append(inits, map[string]any{"name": "clone-repo"})
	}
	f := &fakeClaimAPI{
		claims:   map[string]map[string]any{},
		template: map[string]any{"spec": map[string]any{"podTemplate": map[string]any{"spec": map[string]any{"initContainers": inits}}}},
	}
	ts := httptest.NewServer(f.handler(t))
	t.Cleanup(ts.Close)
	return f, newTestClient(t, ts.URL)
}

func TestCreateWorkspace(t *testing.T) {
	f, c := newFakeClaimAPI(t, true)
	ctx := context.Background()
	w, err := CreateWorkspace(ctx, c, "agentloop", "acme", "feature/x", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(w.Name, "ws-acme-") || len(w.Name) != len("ws-acme-")+6 {
		t.Errorf("name = %q", w.Name)
	}
	if w.Branch != "feature/x" || w.Owner != "alice" || w.Loop != "acme" || w.Ready || w.Reason != "Pending" {
		t.Errorf("workspace = %+v", w)
	}
	body, _ := json.Marshal(f.claims[w.Name])
	for _, want := range []string{
		`"warmPoolRef":{"name":"agentloop-workspace-acme"}`,
		`"env":[{"containerName":"clone-repo","name":"AGENTLOOP_WORKSPACE_BRANCH","value":"feature/x"}]`,
		`"agentloop.io/workspace":"true"`, `"agentloop.io/loop":"acme"`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("claim lacks %s: %s", want, body)
		}
	}

	// The base branch needs no env, and so no clone-repo.
	f2, c2 := newFakeClaimAPI(t, false)
	w2, err := CreateWorkspace(ctx, c2, "agentloop", "acme", "", "bob")
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := json.Marshal(f2.claims[w2.Name]); strings.Contains(string(body), `"env"`) {
		t.Errorf("default-branch claim sets env: %s", body)
	}
	// A branch without a checkout to put it in is refused before any claim.
	if _, err := CreateWorkspace(ctx, c2, "agentloop", "acme", "feature/x", "bob"); !errors.Is(err, ErrInvalidBranch) {
		t.Errorf("branch without clone-repo: err = %v", err)
	}
	if _, err := CreateWorkspace(ctx, c, "agentloop", "acme", "--upload-pack=x", "bob"); !errors.Is(err, ErrInvalidBranch) {
		t.Errorf("option-like branch: err = %v", err)
	}
	if len(f2.claims) != 1 {
		t.Errorf("claims = %d, want only the default-branch one", len(f2.claims))
	}
}

func TestListAndDeleteWorkspaces(t *testing.T) {
	f, c := newFakeClaimAPI(t, true)
	ctx := context.Background()
	f.claims["ws-acme-aaaaaa"] = map[string]any{
		"metadata": map[string]any{
			"name": "ws-acme-aaaaaa", "creationTimestamp": "2026-11-16T19:00:00Z",
			"labels":      workspaceClaimLabels("acme"),
			"annotations": map[string]any{workspaceOwnerAnnotation: "alice", workspaceBranchAnnotation: ""},
		},
		"status": map[string]any{
			"conditions": []any{map[string]any{"type": "Ready", "status": "True", "reason": "SandboxReady", "message": "ok"}},
			"sandbox":    map[string]any{"name": "ws-acme-aaaaaa"},
		},
	}
	f.claims["ws-acme-bbbbbb"] = map[string]any{
		"metadata": map[string]any{"name": "ws-acme-bbbbbb", "creationTimestamp": "2026-11-16T20:00:00Z", "labels": workspaceClaimLabels("acme")},
	}
	f.claims["ws-acme-cccccc"] = map[string]any{
		"metadata": map[string]any{"name": "ws-acme-cccccc", "creationTimestamp": "2026-11-16T20:01:00Z", "labels": workspaceClaimLabels("acme")},
		"status": map[string]any{
			"conditions": []any{map[string]any{"type": "Ready", "status": "False", "reason": "DependenciesNotReady", "message": "Pod exists with phase: Pending"}},
			"sandbox":    map[string]any{"name": "ws-acme-cccccc"},
		},
	}
	f.pods = map[string]map[string]any{"ws-acme-cccccc": {"status": map[string]any{
		"initContainerStatuses": []any{
			map[string]any{"name": "prep-data", "state": map[string]any{"terminated": map[string]any{"exitCode": 0}}},
			map[string]any{"name": "clone-repo",
				"state":     map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff", "message": "back-off 20s"}},
				"lastState": map[string]any{"terminated": map[string]any{"exitCode": 128, "message": "fatal: Remote branch nope not found in upstream origin\n"}}},
		},
	}}}
	// A claim agentloop did not make, as the API server would filter it out.
	f.claims["foreign"] = map[string]any{"metadata": map[string]any{"name": "foreign", "labels": map[string]any{"agentloop.io/loop": "acme"}}}

	list, err := ListWorkspaces(ctx, c, "agentloop", "acme")
	if err != nil {
		t.Fatal(err)
	}
	if f.selector != workspaceSelector("acme") || !strings.Contains(f.selector, "agentloop.io/workspace=true") {
		t.Errorf("selector = %q", f.selector)
	}
	byName := map[string]Workspace{}
	for _, w := range list {
		byName[w.Name] = w
	}
	if a := byName["ws-acme-aaaaaa"]; !a.Ready || a.Owner != "alice" || a.Sandbox != "ws-acme-aaaaaa" || a.Reason != "SandboxReady" {
		t.Errorf("ready workspace = %+v", a)
	}
	if b := byName["ws-acme-bbbbbb"]; b.Ready || b.Reason != "Pending" {
		t.Errorf("pending workspace = %+v", b)
	}
	if c := byName["ws-acme-cccccc"]; c.Reason != "clone-repo: CrashLoopBackOff" || c.Message != "fatal: Remote branch nope not found in upstream origin" {
		t.Errorf("stuck workspace = %+v, want clone-repo's failure", c)
	}

	if err := DeleteWorkspace(ctx, c, "agentloop", "acme", "foreign"); !errors.Is(err, ErrWorkspaceNotFound) {
		t.Errorf("delete foreign claim: err = %v", err)
	}
	if err := DeleteWorkspace(ctx, c, "agentloop", "other", "ws-acme-aaaaaa"); !errors.Is(err, ErrWorkspaceNotFound) {
		t.Errorf("delete another loop's workspace: err = %v", err)
	}
	if _, ok := f.claims["foreign"]; !ok {
		t.Fatal("foreign claim was deleted")
	}
	if err := DeleteWorkspace(ctx, c, "agentloop", "acme", "ws-acme-aaaaaa"); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.claims["ws-acme-aaaaaa"]; ok {
		t.Error("workspace claim still there")
	}
	if err := DeleteWorkspace(ctx, c, "agentloop", "acme", "ws-acme-aaaaaa"); !errors.Is(err, ErrWorkspaceNotFound) {
		t.Errorf("second delete: err = %v", err)
	}
}

func TestValidBranch(t *testing.T) {
	for _, b := range []string{"", "main", "feature/x", "release-1.2", "a_b"} {
		if !ValidBranch(b) {
			t.Errorf("ValidBranch(%q) = false", b)
		}
	}
	for _, b := range []string{"-x", "--upload-pack=x", "a..b", "a b", "a;b", "$(id)", "x/", "x.lock", "a//b", strings.Repeat("a", 201)} {
		if ValidBranch(b) {
			t.Errorf("ValidBranch(%q) = true", b)
		}
	}
}
