package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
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
	noPool   bool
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
		case strings.Contains(r.URL.Path, "/sandboxwarmpools/"):
			if f.noPool {
				notFound()
				return
			}
			_, _ = w.Write([]byte(`{}`))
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
				var opts struct {
					Preconditions struct {
						UID string `json:"uid"`
					} `json:"preconditions"`
				}
				raw, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(raw, &opts)
				uid, _ := c["metadata"].(map[string]any)["uid"].(string)
				if opts.Preconditions.UID != uid {
					w.WriteHeader(http.StatusConflict)
					_, _ = w.Write([]byte(`{"kind":"Status","code":409,"reason":"Conflict"}`))
					return
				}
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
	keys := []string{"ssh-ed25519 AAAAa alice@a", "ssh-ed25519 AAAAb"}
	w, err := CreateWorkspace(ctx, c, "agentloop", "acme", WorkspaceRequest{Branch: "feature/x", Owner: "alice", SSHKeys: keys})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(w.Name, "ws-acme-") || len(w.Name) != len("ws-acme-")+6 {
		t.Errorf("name = %q", w.Name)
	}
	if w.Branch != "feature/x" || w.Owner != "alice" || w.Loop != "acme" || w.Ready || w.Reason != "Pending" || w.SSHKeys != 2 {
		t.Errorf("workspace = %+v", w)
	}
	body, _ := json.Marshal(f.claims[w.Name])
	for _, want := range []string{
		`"warmPoolRef":{"name":"agentloop-workspace-acme"}`,
		`"env":[{"containerName":"clone-repo","name":"AGENTLOOP_WORKSPACE_BRANCH","value":"feature/x"},` +
			`{"name":"AGENTLOOP_SSHD_AUTHORIZED_KEYS","value":"ssh-ed25519 AAAAa alice@a\nssh-ed25519 AAAAb"}]`,
		`"agentloop.io/workspace-ssh-keys":"2"`,
		`"agentloop.io/workspace":"true"`, `"agentloop.io/loop":"acme"`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("claim lacks %s: %s", want, body)
		}
	}

	// The base branch needs no env, and so no clone-repo.
	f2, c2 := newFakeClaimAPI(t, false)
	w2, err := CreateWorkspace(ctx, c2, "agentloop", "acme", WorkspaceRequest{Branch: "", Owner: "bob", SSHKeys: nil})
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := json.Marshal(f2.claims[w2.Name]); strings.Contains(string(body), `"env"`) {
		t.Errorf("default-branch claim sets env: %s", body)
	}
	// A branch without a checkout to put it in is refused before any claim.
	if _, err := CreateWorkspace(ctx, c2, "agentloop", "acme", WorkspaceRequest{Branch: "feature/x", Owner: "bob", SSHKeys: nil}); !errors.Is(err, ErrInvalidBranch) {
		t.Errorf("branch without clone-repo: err = %v", err)
	}
	if _, err := CreateWorkspace(ctx, c, "agentloop", "acme", WorkspaceRequest{Branch: "--upload-pack=x", Owner: "bob", SSHKeys: nil}); !errors.Is(err, ErrInvalidBranch) {
		t.Errorf("option-like branch: err = %v", err)
	}
	if _, err := CreateWorkspace(ctx, c2, "agentloop", "acme", WorkspaceRequest{Branch: "", Owner: "bob", SSHKeys: []string{"ssh-ed25519 AAAA\ncommand=x"}}); err == nil {
		t.Error("key with a line break accepted")
	}
	// The git proxy credentials go to clone-repo, and only when there is one.
	w3, err := CreateWorkspace(ctx, c, "agentloop", "acme", WorkspaceRequest{Owner: "alice", GitURL: "https://al/workspace-git/acme", GitToken: "123.mac"})
	if err != nil {
		t.Fatal(err)
	}
	body3, _ := json.Marshal(f.claims[w3.Name])
	if want := `"env":[{"containerName":"clone-repo","name":"AGENTLOOP_WORKSPACE_GIT_URL","value":"https://al/workspace-git/acme"},` +
		`{"containerName":"clone-repo","name":"AGENTLOOP_WORKSPACE_GIT_TOKEN","value":"123.mac"}]`; !strings.Contains(string(body3), want) {
		t.Errorf("claim lacks %s: %s", want, body3)
	}
	w4, err := CreateWorkspace(ctx, c2, "agentloop", "acme", WorkspaceRequest{Owner: "bob", GitURL: "https://al/workspace-git/acme", GitToken: "123.mac"})
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := json.Marshal(f2.claims[w4.Name]); strings.Contains(string(body), "GIT_TOKEN") {
		t.Errorf("token given to a workspace without clone-repo: %s", body)
	}
	delete(f2.claims, w4.Name)
	if len(f2.claims) != 1 {
		t.Errorf("claims = %d, want only the default-branch one", len(f2.claims))
	}
}

func TestListAndDeleteWorkspaces(t *testing.T) {
	f, c := newFakeClaimAPI(t, true)
	ctx := context.Background()
	f.claims["ws-acme-aaaaaa"] = map[string]any{
		"metadata": map[string]any{
			"name": "ws-acme-aaaaaa", "uid": "uid-a", "creationTimestamp": "2026-11-16T19:00:00Z",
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

func TestCreateWorkspaceWithoutPool(t *testing.T) {
	f, c := newFakeClaimAPI(t, true)
	f.noPool = true
	if _, err := CreateWorkspace(context.Background(), c, "agentloop", "acme", WorkspaceRequest{Branch: "", Owner: "alice", SSHKeys: nil}); !errors.Is(err, ErrWorkspacesNotReady) {
		t.Fatalf("err = %v, want ErrWorkspacesNotReady", err)
	}
	if len(f.claims) != 0 {
		t.Errorf("claim created without a pool: %v", f.claims)
	}
}

// TestDeleteWorkspaceUIDPrecondition: a claim replaced between the label
// check and the delete is not deleted.
func TestDeleteWorkspaceUIDPrecondition(t *testing.T) {
	f, _ := newFakeClaimAPI(t, true)
	f.claims["ws-acme-dddddd"] = map[string]any{"metadata": map[string]any{"name": "ws-acme-dddddd", "uid": "new", "labels": workspaceClaimLabels("acme")}}
	// Simulate the swap: the GET sees uid "old", the DELETE meets uid "new".
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]any{"name": "ws-acme-dddddd", "uid": "old", "labels": workspaceClaimLabels("acme")}})
			return
		}
		f.handler(t)(w, r)
	}))
	defer ts.Close()
	if err := DeleteWorkspace(context.Background(), newTestClient(t, ts.URL), "agentloop", "acme", "ws-acme-dddddd"); !errors.Is(err, ErrWorkspaceNotFound) {
		t.Fatalf("err = %v, want ErrWorkspaceNotFound", err)
	}
	if _, ok := f.claims["ws-acme-dddddd"]; !ok {
		t.Error("the replaced claim was deleted")
	}
}

// TestWorkspaceCloneCommand runs the workspace's clone command under sh with
// git stubbed out: the default branch, a chosen branch, and a hostile value
// that must reach git as one literal argument.
func TestWorkspaceCloneCommand(t *testing.T) {
	env := workspaceTestEnvs()["devcontainer-grpc"]
	spec, err := buildWorkspacePodSpec(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	var script string
	for _, raw := range spec["initContainers"].([]any) {
		if c := raw.(map[string]any); c["name"] == "clone-repo" {
			script = stringSlice(c["command"])[2]
		}
	}
	if script == "" {
		t.Fatal("no clone-repo command")
	}
	marker := filepath.Join(t.TempDir(), "pwned")
	for _, tc := range []struct{ value, want string }{
		{"", "--branch|main|"},
		{"feature/x", "--branch|feature/x|"},
		{"x; touch " + marker + " $(touch " + marker + ")", "--branch|x; touch " + marker + " $(touch " + marker + ")|"},
	} {
		cmd := exec.Command("/bin/sh", "-c", `git() { for a in "$@"; do printf '%s|' "$a"; done; }; touch() { :; }; `+script)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
		if tc.value != "" {
			cmd.Env = append(cmd.Env, WorkspaceBranchEnv+"="+tc.value)
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%q: %v %s", tc.value, err, out)
		}
		if !strings.Contains(string(out), tc.want) {
			t.Errorf("%q: git got %s, want %s", tc.value, out, tc.want)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a branch value ran a command")
	}
}

// TestWorkspaceCloneKeepsCheckout: a new Pod of a workspace whose PVC holds a
// complete checkout (the marker) keeps it and does not run git at all; a
// checkout without the marker (a clone killed halfway) is cloned again, and
// the marker is written only after the clone succeeded (#1551).
func TestWorkspaceCloneKeepsCheckout(t *testing.T) {
	env := workspaceTestEnvs()["devcontainer-grpc"]
	spec, err := buildWorkspacePodSpec(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	var script string
	for _, raw := range spec["initContainers"].([]any) {
		if c := raw.(map[string]any); c["name"] == "clone-repo" {
			script = stringSlice(c["command"])[2]
		}
	}
	dir := filepath.Join(t.TempDir(), "workspace")
	script = strings.ReplaceAll(script, workspaceCloneDir, dir)
	run := func(gitExit int) string {
		t.Helper()
		// The stub "clones" by creating .git, then exits with gitExit.
		stub := fmt.Sprintf(`git() { echo "git $*"; mkdir -p %s/.git; return %d; }; `, dir, gitExit)
		cmd := exec.Command("/bin/sh", "-c", stub+script)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
		out, _ := cmd.CombinedOutput()
		return string(out)
	}
	markerPath := filepath.Join(dir, ".git", workspaceCloneMarker)

	// A failing clone writes no marker.
	if out := run(1); !strings.Contains(out, "git ") {
		t.Fatalf("first clone did not run git: %s", out)
	}
	if _, err := os.Stat(markerPath); err == nil {
		t.Fatal("marker written although the clone failed")
	}
	// A successful clone writes it.
	if out := run(0); !strings.Contains(out, "git ") {
		t.Fatalf("clone did not run git: %s", out)
	}
	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("no marker after a successful clone: %v", err)
	}
	// Unpushed work survives the next Pod: git is not run, nothing removed.
	work := filepath.Join(dir, "unpushed.txt")
	if err := os.WriteFile(work, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := run(1)
	if strings.Contains(out, "git ") || !strings.Contains(out, "keeping the existing checkout") {
		t.Fatalf("second Pod: %s", out)
	}
	if _, err := os.Stat(work); err != nil {
		t.Fatalf("unpushed work removed: %v", err)
	}
}
