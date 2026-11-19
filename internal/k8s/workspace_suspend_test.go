package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeSandboxAPI struct {
	claim   map[string]any
	sandbox map[string]any
	pod     map[string]any
	patches []map[string]any
	// conflictOnce: the first PATCH loses to another resume, which set the
	// Sandbox running meanwhile.
	conflictOnce bool
}

func newFakeSandboxAPI(t *testing.T, ready, reason string, vcts bool, mode string) (*fakeSandboxAPI, *Client) {
	t.Helper()
	f := &fakeSandboxAPI{
		claim: map[string]any{
			"metadata": map[string]any{"name": "ws-acme-1", "labels": workspaceClaimLabels("acme"),
				"annotations": map[string]any{workspaceOwnerAnnotation: "alice"}},
			"status": map[string]any{
				"conditions": []any{map[string]any{"type": "Ready", "status": ready, "reason": reason}},
				"sandbox":    map[string]any{"name": "ws-acme-1"},
			},
		},
		sandbox: map[string]any{
			"metadata": map[string]any{"name": "ws-acme-1", "resourceVersion": "42"},
			"spec": map[string]any{
				"operatingMode": mode,
				"podTemplate": map[string]any{"spec": map[string]any{
					"initContainers": []any{map[string]any{"name": "clone-repo", "env": []any{
						map[string]any{"name": WorkspaceGitURLEnv, "value": "https://al/workspace-git/acme"},
						map[string]any{"name": WorkspaceGitTokenEnv, "value": "old.token"},
					}}},
					"containers": []any{map[string]any{"name": "worker", "env": []any{
						map[string]any{"name": WorkspaceAuthorizedKeysEnv, "value": "ssh-ed25519 OLD removed@x"},
						map[string]any{"name": "OTHER", "value": "kept"},
					}}},
				}},
			},
		},
		pod: map[string]any{"metadata": map[string]any{"name": "ws-acme-1"}, "status": map[string]any{"phase": "Running", "podIP": "10.0.0.9"}},
	}
	if vcts {
		f.sandbox["spec"].(map[string]any)["volumeClaimTemplates"] = []any{map[string]any{"metadata": map[string]any{"name": "data"}}}
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/sandboxclaims/ws-acme-1"):
			_ = json.NewEncoder(w).Encode(f.claim)
		case strings.HasSuffix(r.URL.Path, "/sandboxes/ws-acme-1") && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(f.sandbox)
		case strings.HasSuffix(r.URL.Path, "/sandboxes/ws-acme-1") && r.Method == http.MethodPatch:
			if ct := r.Header.Get("Content-Type"); ct != "application/merge-patch+json" {
				t.Errorf("patch content type %q", ct)
			}
			b, _ := io.ReadAll(r.Body)
			var p map[string]any
			_ = json.Unmarshal(b, &p)
			if f.conflictOnce {
				f.conflictOnce = false
				f.sandbox["spec"].(map[string]any)["operatingMode"] = "Running"
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"kind":"Status","code":409,"reason":"Conflict"}`))
				return
			}
			f.patches = append(f.patches, p)
			_, _ = w.Write([]byte(`{}`))
		case strings.HasSuffix(r.URL.Path, "/pods/ws-acme-1"):
			_ = json.NewEncoder(w).Encode(f.pod)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	return f, newTestClient(t, ts.URL)
}

func TestSuspendWorkspace(t *testing.T) {
	ctx := context.Background()
	f, c := newFakeSandboxAPI(t, "True", "DependenciesReady", true, "Running")
	if err := SuspendWorkspace(ctx, c, "agentloop", "acme", "ws-acme-1"); err != nil {
		t.Fatal(err)
	}
	if len(f.patches) != 1 || jsonOf(f.patches[0]) != `{"spec":{"operatingMode":"Suspended"}}` {
		t.Errorf("patches %v", f.patches)
	}
	// Without a PVC the state would be lost: refused, nothing patched.
	f2, c2 := newFakeSandboxAPI(t, "True", "DependenciesReady", false, "Running")
	if err := SuspendWorkspace(ctx, c2, "agentloop", "acme", "ws-acme-1"); !errors.Is(err, ErrWorkspaceNotPersistent) {
		t.Errorf("emptyDir workspace: %v", err)
	}
	if len(f2.patches) != 0 {
		t.Errorf("patched %v", f2.patches)
	}
	// Another loop's workspace is not found.
	if err := SuspendWorkspace(ctx, c, "agentloop", "other", "ws-acme-1"); !errors.Is(err, ErrWorkspaceNotFound) {
		t.Errorf("other loop: %v", err)
	}
}

func TestResumeWorkspace(t *testing.T) {
	ctx := context.Background()
	f, c := newFakeSandboxAPI(t, "False", sandboxSuspendedReason, true, "Suspended")
	refresh := WorkspaceRefresh{SSHKeys: []string{"ssh-ed25519 NEW a@b", "ssh-ed25519 NEW2"}, GitToken: "new.token"}
	if err := ResumeWorkspace(ctx, c, "agentloop", "acme", "ws-acme-1", refresh); err != nil {
		t.Fatal(err)
	}
	if len(f.patches) != 1 {
		t.Fatalf("patches %v", f.patches)
	}
	got := jsonOf(f.patches[0])
	for _, want := range []string{
		`"metadata":{"resourceVersion":"42"}`,
		`"operatingMode":"Running"`,
		`{"name":"AGENTLOOP_WORKSPACE_GIT_TOKEN","value":"new.token"}`,
		`{"name":"AGENTLOOP_SSHD_AUTHORIZED_KEYS","value":"ssh-ed25519 NEW a@b\nssh-ed25519 NEW2"}`,
		`{"name":"OTHER","value":"kept"}`,
		`{"name":"AGENTLOOP_WORKSPACE_GIT_URL","value":"https://al/workspace-git/acme"}`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("patch lacks %s:\n%s", want, got)
		}
	}
	if strings.Contains(got, "OLD") || strings.Contains(got, "old.token") {
		t.Errorf("old credentials kept:\n%s", got)
	}
	// A running workspace is left alone.
	f2, c2 := newFakeSandboxAPI(t, "True", "DependenciesReady", true, "Running")
	if err := ResumeWorkspace(ctx, c2, "agentloop", "acme", "ws-acme-1", refresh); err != nil || len(f2.patches) != 0 {
		t.Errorf("running: %v %v", err, f2.patches)
	}
}

func TestWorkspaceSSHTargetSuspendedAndTerminating(t *testing.T) {
	ctx := context.Background()
	_, c := newFakeSandboxAPI(t, "False", sandboxSuspendedReason, true, "Suspended")
	w, _, err := WorkspaceSSHTarget(ctx, c, "agentloop", "acme", "ws-acme-1")
	if !errors.Is(err, ErrWorkspaceSuspended) || w == nil || !w.Suspended || w.Owner != "alice" {
		t.Errorf("suspended: %+v %v", w, err)
	}
	// Right after a resume the claim may still say Ready while the old Pod
	// terminates: not a target.
	f, c2 := newFakeSandboxAPI(t, "True", "DependenciesReady", true, "Running")
	f.pod["metadata"].(map[string]any)["deletionTimestamp"] = "2026-11-19T10:00:00Z"
	if _, _, err := WorkspaceSSHTarget(ctx, c2, "agentloop", "acme", "ws-acme-1"); !errors.Is(err, ErrWorkspaceNotReady) {
		t.Errorf("terminating pod: %v", err)
	}
	delete(f.pod["metadata"].(map[string]any), "deletionTimestamp")
	if _, addr, err := WorkspaceSSHTarget(ctx, c2, "agentloop", "acme", "ws-acme-1"); err != nil || addr == "" {
		t.Errorf("running: %q %v", addr, err)
	}
}

func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// Two connects resume at once: the loser's patch conflicts, its second look
// finds the Sandbox running, and it succeeds without patching again.
func TestResumeWorkspaceConcurrent(t *testing.T) {
	f, c := newFakeSandboxAPI(t, "False", sandboxSuspendedReason, true, "Suspended")
	f.conflictOnce = true
	if err := ResumeWorkspace(context.Background(), c, "agentloop", "acme", "ws-acme-1", WorkspaceRefresh{}); err != nil {
		t.Fatal(err)
	}
	if len(f.patches) != 0 {
		t.Errorf("patched again: %v", f.patches)
	}
}

func TestSuspendWithoutSandbox(t *testing.T) {
	f, c := newFakeSandboxAPI(t, "False", "Pending", true, "Running")
	f.claim["status"].(map[string]any)["sandbox"] = map[string]any{}
	if err := SuspendWorkspace(context.Background(), c, "agentloop", "acme", "ws-acme-1"); !errors.Is(err, ErrWorkspaceNotReady) {
		t.Errorf("no sandbox: %v", err)
	}
}

func TestSetEnvValues(t *testing.T) {
	containers := []any{map[string]any{"env": []any{
		map[string]any{"name": "A", "value": "old"},
		map[string]any{"name": "B", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": "s"}}},
		map[string]any{"name": "C", "value": "c"},
	}}}
	if !setEnvValues(containers, map[string]string{"A": "", "B": "x", "D": "d"}) {
		t.Fatal("no change reported")
	}
	got := jsonOf(containers)
	// A removed key list empties the variable (nobody may log in); valueFrom
	// and unknown names are left alone.
	if got != `[{"env":[{"name":"A","value":""},{"name":"B","valueFrom":{"secretKeyRef":{"name":"s"}}},{"name":"C","value":"c"}]}]` {
		t.Errorf("containers %s", got)
	}
	if setEnvValues(containers, map[string]string{"C": "c"}) {
		t.Error("unchanged value reported as change")
	}
}
