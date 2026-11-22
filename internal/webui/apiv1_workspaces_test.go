package webui

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/k8s"
	"github.com/guettli/agentloop/internal/webui/apiv1"
	"github.com/guettli/agentloop/internal/webui/store"
)

type fakeWorkspaces struct {
	list    []k8s.Workspace
	created []string // "loop branch owner"
	keys    [][]string
	reqs    []k8s.WorkspaceRequest
	deleted []string // "loop name"
	err     error
	// target answers SSHTarget.
	target    *k8s.Workspace
	targetErr error
	addr      string
	suspended []string // "loop name"
	resumed   []string // "loop name"
	refreshes []k8s.WorkspaceRefresh
	stateErr  error
	all       []k8s.Workspace
	// markMu guards marked: MarkActive runs from the tunnel handler's
	// goroutine when a real (httptest.Server) tunnel closes, so two tunnels
	// ending together append concurrently (issue #1565). Read it through
	// markedList.
	markMu sync.Mutex
	marked []string // "name time"
	// onSuspend runs inside Suspend (to observe the idle timer's lock).
	onSuspend func()
}

func (f *fakeWorkspaces) ListAll(_ context.Context) ([]k8s.Workspace, error) { return f.all, nil }

func (f *fakeWorkspaces) MarkActive(_ context.Context, name string, t time.Time) error {
	f.markMu.Lock()
	defer f.markMu.Unlock()
	f.marked = append(f.marked, name+" "+t.UTC().Format(time.RFC3339))
	return nil
}

func (f *fakeWorkspaces) markedList() []string {
	f.markMu.Lock()
	defer f.markMu.Unlock()
	return append([]string(nil), f.marked...)
}

func (f *fakeWorkspaces) Suspend(_ context.Context, loop, name string) error {
	if f.onSuspend != nil {
		f.onSuspend()
	}
	if f.stateErr != nil {
		return f.stateErr
	}
	f.suspended = append(f.suspended, loop+" "+name)
	return nil
}

func (f *fakeWorkspaces) Resume(_ context.Context, loop, name string, refresh k8s.WorkspaceRefresh) error {
	if f.stateErr != nil {
		return f.stateErr
	}
	f.resumed = append(f.resumed, loop+" "+name)
	f.refreshes = append(f.refreshes, refresh)
	return nil
}

func (f *fakeWorkspaces) SSHTarget(_ context.Context, loop, name string) (*k8s.Workspace, string, error) {
	return f.target, f.addr, f.targetErr
}

func (f *fakeWorkspaces) List(_ context.Context, loop string) ([]k8s.Workspace, error) {
	return f.list, f.err
}

func (f *fakeWorkspaces) Create(_ context.Context, loop string, req k8s.WorkspaceRequest) (*k8s.Workspace, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.created = append(f.created, loop+" "+req.Branch+" "+req.Owner)
	f.keys = append(f.keys, req.SSHKeys)
	f.reqs = append(f.reqs, req)
	return &k8s.Workspace{Name: "ws-" + loop + "-abcdef", Loop: loop, Branch: req.Branch, Owner: req.Owner, Reason: "Pending"}, nil
}

func (f *fakeWorkspaces) Delete(_ context.Context, loop, name string) error {
	if f.err != nil {
		return f.err
	}
	if name == "missing" {
		return k8s.ErrWorkspaceNotFound
	}
	f.deleted = append(f.deleted, loop+" "+name)
	return nil
}

func TestAPIv1Workspaces(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	fake := &fakeWorkspaces{list: []k8s.Workspace{{
		Name: "ws-demo-111111", Loop: "demo", Owner: "alice", Ready: true, Reason: "SandboxReady",
		Sandbox: "ws-demo-111111", Created: time.Date(2026, 11, 16, 20, 0, 0, 0, time.UTC),
	}}}
	s.cfg.Workspaces = fake

	w := authedAPI(t, s, http.MethodGet, "/api/v1/repos/demo/workspaces", "")
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	var list []apiv1.Workspace
	decode(t, w, &list)
	if len(list) != 1 || list[0].Name != "ws-demo-111111" || !list[0].Ready || list[0].Owner != "alice" {
		t.Errorf("list = %+v", list)
	}

	w = authedAPIAs(t, s, "bob", http.MethodPost, "/api/v1/repos/demo/workspaces", `{"branch":"feature/x"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if fmt.Sprint(fake.created) != "[demo feature/x bob]" {
		t.Errorf("created = %v, want the caller as owner", fake.created)
	}
	w = authedAPI(t, s, http.MethodPost, "/api/v1/repos/demo/workspaces", `{}`)
	if w.Code != http.StatusCreated || fake.created[1] != "demo  alice" {
		t.Errorf("create default branch: %d %v", w.Code, fake.created)
	}
	// Without a token encryption key there is no git proxy to clone through.
	if r := fake.reqs[0]; r.GitURL != "" || r.GitToken != "" {
		t.Errorf("git proxy without a key: %+v", r)
	}
	s.cfg.TokenEncKey = make([]byte, 32)
	s.cfg.Origins = []string{"http://localhost:8080", "https://al.example/"}
	w = authedAPI(t, s, http.MethodPost, "/api/v1/repos/demo/workspaces", `{}`)
	r := fake.reqs[len(fake.reqs)-1]
	if w.Code != http.StatusCreated || r.GitURL != "https://al.example/workspace-git/demo" || !s.checkWorkspaceGitToken("demo", r.GitToken, s.now()) {
		t.Errorf("create with git proxy: %d %+v", w.Code, r)
	}
	fake.created = fake.created[:2]

	w = authedAPI(t, s, http.MethodDelete, "/api/v1/repos/demo/workspaces/ws-demo-111111", "")
	if w.Code != http.StatusNoContent || fmt.Sprint(fake.deleted) != "[demo ws-demo-111111]" {
		t.Errorf("delete: %d %v", w.Code, fake.deleted)
	}
	if w = authedAPI(t, s, http.MethodDelete, "/api/v1/repos/demo/workspaces/missing", ""); w.Code != http.StatusNotFound {
		t.Errorf("delete missing: %d", w.Code)
	}
	if w = authedAPI(t, s, http.MethodGet, "/api/v1/repos/nope/workspaces", ""); w.Code != http.StatusNotFound {
		t.Errorf("unknown repo: %d", w.Code)
	}

	fake.err = fmt.Errorf("%w: bad", k8s.ErrInvalidBranch)
	if w = authedAPI(t, s, http.MethodPost, "/api/v1/repos/demo/workspaces", `{"branch":"-x"}`); w.Code != http.StatusBadRequest {
		t.Errorf("invalid branch: %d", w.Code)
	}
	fake.err = fmt.Errorf("%w: demo", k8s.ErrWorkspacesNotReady)
	if w = authedAPI(t, s, http.MethodPost, "/api/v1/repos/demo/workspaces", `{}`); w.Code != http.StatusConflict {
		t.Errorf("no pool yet: %d", w.Code)
	}
	// A backend failure is 502 (503 means "not enabled" to the UI) and does
	// not leak the cluster's internals.
	fake.err = fmt.Errorf("k8s api 500: /apis/extensions.agents.x-k8s.io/v1beta1/namespaces/agentloop/sandboxclaims: etcd down")
	for _, m := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		target, body := "/api/v1/repos/demo/workspaces", `{}`
		if m == http.MethodDelete {
			target, body = target+"/x", ""
		}
		if m == http.MethodGet {
			body = ""
		}
		w = authedAPI(t, s, m, target, body)
		if w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), "namespaces/agentloop") {
			t.Errorf("%s backend error: %d %s", m, w.Code, w.Body)
		}
	}

	s.cfg.Workspaces = nil
	if w = authedAPI(t, s, http.MethodGet, "/api/v1/repos/demo/workspaces", ""); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "workspace-templates") {
		t.Errorf("disabled: %d %s", w.Code, w.Body)
	}
}

// TestAPIv1WorkspacesTokenScopes: a read token may list but not create or
// delete workspaces.
func TestAPIv1WorkspacesTokenScopes(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	fake := &fakeWorkspaces{}
	s.cfg.Workspaces = fake
	_, raw, err := s.cfg.Store.NewToken("alice", "ro", []string{store.TokenScopeRead}, s.now().Add(time.Hour), s.now())
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, target, body string) int {
		var r *http.Request
		if body == "" {
			r = httptest.NewRequest(method, target, nil)
		} else {
			r = httptest.NewRequest(method, target, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
		}
		r.Header.Set("Authorization", "Bearer "+raw)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Code
	}
	if c := do(http.MethodGet, "/api/v1/repos/demo/workspaces", ""); c != http.StatusOK {
		t.Errorf("read token list: %d", c)
	}
	if c := do(http.MethodPost, "/api/v1/repos/demo/workspaces", `{}`); c != http.StatusForbidden {
		t.Errorf("read token create: %d", c)
	}
	if c := do(http.MethodDelete, "/api/v1/repos/demo/workspaces/x", ""); c != http.StatusForbidden {
		t.Errorf("read token delete: %d", c)
	}
	if len(fake.created)+len(fake.deleted) != 0 {
		t.Errorf("read token changed workspaces: %v %v", fake.created, fake.deleted)
	}
}

func TestAPIv1WorkspaceSuspendResume(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	fake := &fakeWorkspaces{
		target:    &k8s.Workspace{Name: "ws-demo-1", Loop: "demo", Owner: "alice", Suspended: true},
		targetErr: k8s.ErrWorkspaceSuspended,
	}
	s.cfg.Workspaces = fake
	if w := authedAPIAs(t, s, "alice", http.MethodPost, "/api/v1/ssh-keys", `{"key":"`+testCLIPubKey+`"}`); w.Code != http.StatusCreated {
		t.Fatalf("add key: %d %s", w.Code, w.Body)
	}
	if w := authedAPIAs(t, s, "bob", http.MethodPost, "/api/v1/repos/demo/workspaces/ws-demo-1/suspend", ""); w.Code != http.StatusNoContent {
		t.Fatalf("suspend: %d %s", w.Code, w.Body)
	}
	if w := authedAPIAs(t, s, "bob", http.MethodPost, "/api/v1/repos/demo/workspaces/ws-demo-1/resume", ""); w.Code != http.StatusNoContent {
		t.Fatalf("resume: %d %s", w.Code, w.Body)
	}
	if fmt.Sprint(fake.suspended, fake.resumed) != "[demo ws-demo-1] [demo ws-demo-1]" {
		t.Errorf("calls %v %v", fake.suspended, fake.resumed)
	}
	// The refresh carries the owner's keys (alice's, not the caller's) and a
	// clone token when the git proxy is configured.
	if r := fake.refreshes[0]; len(r.SSHKeys) != 1 || !strings.Contains(r.SSHKeys[0], "laptop") {
		t.Errorf("refresh %+v", r)
	}
	fake.target, fake.targetErr = nil, k8s.ErrWorkspaceNotFound
	if w := authedAPIAs(t, s, "alice", http.MethodPost, "/api/v1/repos/demo/workspaces/missing/resume", ""); w.Code != http.StatusNotFound {
		t.Errorf("unknown: %d", w.Code)
	}
	fake.stateErr = k8s.ErrWorkspaceNotPersistent
	if w := authedAPIAs(t, s, "alice", http.MethodPost, "/api/v1/repos/demo/workspaces/ws-demo-1/suspend", ""); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "emptyDir") {
		t.Errorf("not persistent: %d %s", w.Code, w.Body)
	}
}

// Connecting to a paused workspace resumes it (#1551) and answers 409
// workspace-starting; someone else's paused workspace is not touched.
func TestSSHTunnelResumesSuspendedWorkspace(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	fake := &fakeWorkspaces{
		target:    &k8s.Workspace{Name: "ws-demo-1", Owner: "alice", Suspended: true},
		targetErr: k8s.ErrWorkspaceSuspended,
	}
	s.cfg.Workspaces = fake
	tunnel := func(user string) *httptest.ResponseRecorder {
		_, tok, err := s.cfg.Store.NewToken(user, "ssh", []string{store.TokenScopeSSH}, time.Time{}, s.now())
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/api/v1/repos/demo/workspaces/ws-demo-1/ssh", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		return rec
	}
	if w := tunnel("bob"); w.Code != http.StatusForbidden || len(fake.resumed) != 0 || len(fake.markedList()) != 0 {
		t.Fatalf("bob: %d, resumed %v, marked active %v", w.Code, fake.resumed, fake.markedList())
	}
	w := tunnel("alice")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "workspace-starting") {
		t.Fatalf("alice: %d %s", w.Code, w.Body)
	}
	if fmt.Sprint(fake.resumed) != "[demo ws-demo-1]" {
		t.Errorf("resumed %v", fake.resumed)
	}
	if len(fake.markedList()) != 1 {
		t.Errorf("owner's attempt not recorded as activity: %v", fake.markedList())
	}
	// A workspace stuck on a container is not "starting": no retry code.
	fake.target = &k8s.Workspace{Name: "ws-demo-1", Owner: "alice", Reason: "clone-repo: CrashLoopBackOff"}
	fake.targetErr = k8s.ErrWorkspaceNotReady
	if w := tunnel("alice"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "workspace-failed") ||
		!strings.Contains(w.Body.String(), "CrashLoopBackOff") {
		t.Errorf("stuck: %d %s", w.Code, w.Body)
	}
	fake.target.Reason = "Pending"
	if w := tunnel("alice"); !strings.Contains(w.Body.String(), "workspace-starting") {
		t.Errorf("pending: %d %s", w.Code, w.Body)
	}
}
