package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/guettli/agentloop/internal/agent"
)

// workspaceTestTemplate is shaped like the production Job-template ConfigMap:
// a prep-data init container (whose mkdir list depends on the run's paths), a
// /data volume, a read-only mount, imagePullSecrets and a pod securityContext.
func workspaceTestTemplate() PodSpec {
	return PodSpec{
		"restartPolicy":      "Never",
		"serviceAccountName": "agentloop",
		"securityContext":    map[string]any{"runAsUser": float64(1000), "fsGroup": float64(1000)},
		"imagePullSecrets":   []any{map[string]any{"name": "registry-pull"}},
		"tolerations":        []any{map[string]any{"key": "virtual-node.liqo.io/not-allowed", "operator": "Exists", "effect": "NoExecute"}},
		"initContainers": []any{
			map[string]any{"name": "inject-agentloop", "command": []any{"cp", "/usr/local/bin/agentloop", "/agentloop-bin/"}},
			map[string]any{"name": "prep-data", "command": []any{"/bin/true"}},
		},
		"containers": []any{map[string]any{
			"name": "worker",
			"env":  []any{map[string]any{"name": "HOME", "value": "/data/home"}},
			"volumeMounts": []any{
				map[string]any{"name": "data", "mountPath": "/data"},
				map[string]any{"name": "bin", "mountPath": "/agentloop-bin"},
			},
		}},
		"volumes": []any{
			map[string]any{"name": "data", "emptyDir": map[string]any{}},
			map[string]any{"name": "bin", "emptyDir": map[string]any{}},
		},
	}
}

var workspaceTestGRPC = &GRPCWorkerConfig{
	RepoURL:          "https://forge.example/acme/acme.git",
	HeadBranch:       "main",
	CredentialHelper: "!/agentloop-bin/agentloop git-credential",
	Endpoint:         "agentloop-runstore.agentloop.svc:9090",
	Token:            "runstore-token",
}

func workspaceTestEnvs() map[string]podEnv {
	base := func() podEnv {
		return podEnv{
			Template:            workspaceTestTemplate(),
			LoopName:            "acme",
			AgentloopBinary:     "/agentloop-bin/agentloop",
			DefaultImage:        "ghcr.io/guettli/agentloop:v0.0.1",
			EnvbuilderImage:     DefaultEnvbuilderImage,
			EnvbuilderCacheRepo: DefaultEnvbuilderCacheRepo,
		}
	}
	envs := map[string]podEnv{}
	e := base()
	envs["plain"] = e
	e = base()
	e.WorkerImage = "ghcr.io/acme/dev:1"
	envs["plain-worker-image"] = e
	e = base()
	e.GRPC = workspaceTestGRPC
	envs["grpc"] = e
	e = base()
	e.Devcontainer, e.WorkerImage = true, "ghcr.io/acme/dev:1"
	envs["devcontainer"] = e
	e = base()
	e.Devcontainer, e.WorkerImage, e.GRPC = true, "ghcr.io/acme/dev:1", workspaceTestGRPC
	envs["devcontainer-grpc"] = e
	return envs
}

// workerAsWorkspace turns a worker PodSpec into what the workspace PodSpec of
// the same loop must be, by applying exactly the intended differences — and
// nothing else. If the workspace builder ever changes any other field, the
// comparison in TestWorkspacePodDiffersFromWorkerOnlyAsIntended fails. The
// list here is the contract:
//
//   - container[0]: the main process (plain: command/args; devcontainer: the
//     envbuilder init script and workspace folder),
//   - container[0]: no AGENTLOOP_ISSUE_* and no RUNSTORE_* env vars,
//   - no issue-level "-env" envFrom ref and no issue-level "-files" volume,
//   - no terminationGracePeriodSeconds (worker wind-down only),
//   - the prep-data and clone-repo init commands use the workspace's paths.
func workerAsWorkspace(t *testing.T, worker PodSpec, env podEnv) PodSpec {
	t.Helper()
	spec, err := deepCopyPodSpec(worker)
	if err != nil {
		t.Fatal(err)
	}
	delete(spec, "terminationGracePeriodSeconds")
	containers := spec["containers"].([]any)
	c0 := containers[0].(map[string]any)

	if env.Devcontainer {
		var kept []any
		for _, raw := range c0["env"].([]any) {
			e := raw.(map[string]any)
			switch name := e["name"].(string); {
			case strings.HasPrefix(name, "AGENTLOOP_ISSUE_"), strings.HasPrefix(name, "RUNSTORE_"):
				continue
			case name == "ENVBUILDER_INIT_SCRIPT":
				e["value"] = "export HOME='/data/home'; exec 'sleep' 'infinity'"
			case name == "ENVBUILDER_WORKSPACE_FOLDER":
				e["value"] = workspaceCloneDir
			}
			kept = append(kept, e)
		}
		c0["env"] = kept
	} else {
		c0["command"] = []any{"sleep"}
		c0["args"] = []any{"infinity"}
		var kept []any
		for _, raw := range c0["env"].([]any) {
			name := raw.(map[string]any)["name"].(string)
			if strings.HasPrefix(name, "AGENTLOOP_ISSUE_") || strings.HasPrefix(name, "RUNSTORE_") {
				continue
			}
			kept = append(kept, raw)
		}
		c0["env"] = kept
	}

	issueLevel := func(name string) bool { return strings.Contains(name, "-issue-42-") }
	var envFrom []any
	for _, raw := range c0["envFrom"].([]any) {
		if issueLevel(raw.(map[string]any)["secretRef"].(map[string]any)["name"].(string)) {
			continue
		}
		envFrom = append(envFrom, raw)
	}
	c0["envFrom"] = envFrom
	issueVolumes := map[string]bool{}
	var volumes []any
	for _, raw := range spec["volumes"].([]any) {
		v := raw.(map[string]any)
		if s, ok := v["secret"].(map[string]any); ok && issueLevel(s["secretName"].(string)) {
			issueVolumes[v["name"].(string)] = true
			continue
		}
		volumes = append(volumes, v)
	}
	spec["volumes"] = volumes
	if mounts, ok := c0["volumeMounts"].([]any); ok {
		var kept []any
		for _, raw := range mounts {
			if issueVolumes[raw.(map[string]any)["name"].(string)] {
				continue
			}
			kept = append(kept, raw)
		}
		c0["volumeMounts"] = kept
	}

	// The init commands embed the run's paths; their exact workspace form is
	// asserted separately, so compare everything else about them.
	for _, raw := range spec["initContainers"].([]any) {
		ic := raw.(map[string]any)
		if n := ic["name"]; n == "prep-data" || n == "clone-repo" {
			delete(ic, "command")
		}
	}
	return spec
}

func withoutInitCommands(t *testing.T, spec PodSpec, names ...string) PodSpec {
	t.Helper()
	cp, err := deepCopyPodSpec(spec)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range cp["initContainers"].([]any) {
		ic := raw.(map[string]any)
		for _, n := range names {
			if ic["name"] == n {
				delete(ic, "command")
			}
		}
	}
	return cp
}

func initCommand(spec PodSpec, name string) string {
	for _, raw := range spec["initContainers"].([]any) {
		ic := raw.(map[string]any)
		if ic["name"] == name {
			b, _ := json.Marshal(ic["command"])
			return string(b)
		}
	}
	return ""
}

// TestWorkspacePodDiffersFromWorkerOnlyAsIntended is the acceptance check of
// #1516 step A2: an IDE workspace of a repo runs in the same environment as
// the agents working on that repo's issues.
func TestWorkspacePodDiffersFromWorkerOnlyAsIntended(t *testing.T) {
	for name, env := range workspaceTestEnvs() {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			worker, err := buildWorkerPodSpec(ctx, workerPodInput{
				podEnv:         env,
				ACPXConfigPath: "/data/agentloop/acme/issues/42.meta/run-1/acpx-config",
				Issue:          agent.Issue{Number: 42, Title: "Fix it", URL: "https://forge.example/acme/acme/issues/42"},
				Spec: agent.StartSpec{
					Config:     &agent.Config{Agent: "claude", Timeout: 1800},
					Session:    "agentloop-acme-issue-42-code",
					CloneDir:   "/data/agentloop/acme/issues/42",
					PromptPath: "/data/agentloop/acme/issues/42.meta/run-1/prompt.md",
					OutputPath: "/data/agentloop/acme/issues/42.meta/run-1/output.json",
					StderrPath: "/data/agentloop/acme/issues/42.meta/run-1/stderr",
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			workspace, err := buildWorkspacePodSpec(ctx, env)
			if err != nil {
				t.Fatal(err)
			}

			want, err := json.MarshalIndent(workerAsWorkspace(t, worker, env), "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			got, err := json.MarshalIndent(withoutInitCommands(t, workspace, "prep-data", "clone-repo"), "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(want, got) {
				t.Fatalf("workspace PodSpec differs from the worker's beyond the intended fields:\n%s", lineDiff(string(want), string(got)))
			}

			if cmd := initCommand(workspace, "prep-data"); !strings.Contains(cmd, workspaceCloneDir) || strings.Contains(cmd, "issues/42") {
				t.Errorf("workspace prep-data must create %s and no issue dir, got %s", workspaceCloneDir, cmd)
			}
			cloneCmd := initCommand(workspace, "clone-repo")
			clonesInInit := env.Devcontainer && env.GRPC != nil
			if clonesInInit && !strings.Contains(cloneCmd, workspaceCloneDir) {
				t.Errorf("workspace clone-repo must clone into %s, got %s", workspaceCloneDir, cloneCmd)
			}
			if !clonesInInit && cloneCmd != "" {
				t.Errorf("unexpected clone-repo init container: %s", cloneCmd)
			}
			if !clonesInInit && strings.Contains(string(got), "runstore-token") {
				t.Error("RunStore token reached a workspace that does not clone in an init container")
			}
		})
	}
}

// TestWorkspaceMainContainerHasNoRunStoreToken: a developer gets a shell in
// container[0], so it must never carry the RunStore token, in any mode.
func TestWorkspaceMainContainerHasNoRunStoreToken(t *testing.T) {
	for name, env := range workspaceTestEnvs() {
		t.Run(name, func(t *testing.T) {
			spec, err := buildWorkspacePodSpec(context.Background(), env)
			if err != nil {
				t.Fatal(err)
			}
			c0, err := json.Marshal(spec["containers"].([]any)[0])
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(c0), "RUNSTORE_") || strings.Contains(string(c0), "runstore-token") {
				t.Errorf("workspace container[0] carries RunStore access: %s", c0)
			}
		})
	}
}

// TestWorkspaceTemplateGolden pins the SandboxTemplate object written for a
// loop. Regenerate with UPDATE_GOLDEN=1 and review the diff.
func TestWorkspaceTemplateGolden(t *testing.T) {
	for _, name := range []string{"plain", "devcontainer-grpc"} {
		t.Run(name, func(t *testing.T) {
			env := workspaceTestEnvs()[name]
			d := &JobDispatcher{
				Namespace: "agentloop", LoopName: env.LoopName, Template: env.Template,
				AgentloopBinary: env.AgentloopBinary, WorkerImage: env.WorkerImage, DefaultImage: env.DefaultImage,
				Devcontainer: env.Devcontainer, GRPC: env.GRPC,
			}
			tmpl, err := d.buildWorkspaceTemplate(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			got, err := json.MarshalIndent(tmpl, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, '\n')
			golden := filepath.Join("testdata", "workspace-template", name+".json")
			if os.Getenv("UPDATE_GOLDEN") == "1" {
				if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(golden, got, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatalf("read golden (run with UPDATE_GOLDEN=1 to create): %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("SandboxTemplate for %s differs from %s:\n%s", name, golden, lineDiff(string(want), string(got)))
			}
		})
	}
}

// fakeSandboxTemplateAPI is a minimal SandboxTemplate endpoint: it stores one
// object per name, bumps resourceVersion on writes and records every request.
type fakeSandboxTemplateAPI struct {
	mu       sync.Mutex
	objects  map[string]map[string]any
	requests []string
	rv       int
}

func (f *fakeSandboxTemplateAPI) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)
		const prefix = "/apis/extensions.agents.x-k8s.io/v1beta1/namespaces/agentloop/sandboxtemplates"
		name := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, prefix), "/")
		var body map[string]any
		if r.Body != nil {
			raw, _ := io.ReadAll(r.Body)
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &body); err != nil {
					t.Errorf("decode %s body: %v", r.Method, err)
				}
			}
		}
		switch r.Method {
		case http.MethodGet:
			obj, ok := f.objects[name]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"kind":"Status","code":404,"reason":"NotFound"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(obj)
		case http.MethodPost:
			meta := body["metadata"].(map[string]any)
			f.rv++
			meta["resourceVersion"] = itoaRV(f.rv)
			f.objects[meta["name"].(string)] = body
			_ = json.NewEncoder(w).Encode(body)
		case http.MethodPut:
			cur, ok := f.objects[name]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if body["metadata"].(map[string]any)["resourceVersion"] != cur["metadata"].(map[string]any)["resourceVersion"] {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"kind":"Status","code":409,"reason":"Conflict"}`))
				return
			}
			f.rv++
			body["metadata"].(map[string]any)["resourceVersion"] = itoaRV(f.rv)
			f.objects[name] = body
			_ = json.NewEncoder(w).Encode(body)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}
}

func itoaRV(i int) string { return strconv.Itoa(i) }

func (f *fakeSandboxTemplateAPI) takeRequests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.requests
	f.requests = nil
	return r
}

// TestWorkspaceTemplatesEnsure: the first Ensure creates the template, an
// unchanged one makes no API call at all, a changed environment updates it
// with the current resourceVersion, and a fresh WorkspaceTemplates (daemon
// restart) writes it once more.
func TestWorkspaceTemplatesEnsure(t *testing.T) {
	api := &fakeSandboxTemplateAPI{objects: map[string]map[string]any{}}
	ts := httptest.NewServer(api.handler(t))
	defer ts.Close()

	newDispatcher := func(workerImage string) *JobDispatcher {
		return &JobDispatcher{
			Client: newTestClient(t, ts.URL), Namespace: "agentloop", LoopName: "acme",
			Template: workspaceTestTemplate(), AgentloopBinary: "/agentloop-bin/agentloop",
			DefaultImage: "ghcr.io/guettli/agentloop:v0.0.1", WorkerImage: workerImage, GRPC: workspaceTestGRPC,
		}
	}
	name := WorkspaceTemplateName("acme")
	path := "/apis/extensions.agents.x-k8s.io/v1beta1/namespaces/agentloop/sandboxtemplates"
	ctx := context.Background()
	w := NewWorkspaceTemplates()

	if err := w.Ensure(ctx, newDispatcher("ghcr.io/acme/dev:1")); err != nil {
		t.Fatalf("first Ensure: %v", err)
	}
	if got, want := api.takeRequests(), []string{"GET " + path + "/" + name, "POST " + path}; !reflect.DeepEqual(got, want) {
		t.Fatalf("first Ensure requests = %v, want %v", got, want)
	}

	if err := w.Ensure(ctx, newDispatcher("ghcr.io/acme/dev:1")); err != nil {
		t.Fatalf("unchanged Ensure: %v", err)
	}
	if got := api.takeRequests(); len(got) != 0 {
		t.Fatalf("unchanged template must not touch the API, got %v", got)
	}

	if err := w.Ensure(ctx, newDispatcher("ghcr.io/acme/dev:2")); err != nil {
		t.Fatalf("changed Ensure: %v", err)
	}
	if got, want := api.takeRequests(), []string{"GET " + path + "/" + name, "PUT " + path + "/" + name}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changed Ensure requests = %v, want %v", got, want)
	}
	stored := api.objects[name]
	img := stored["spec"].(map[string]any)["podTemplate"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)["image"]
	if img != "ghcr.io/acme/dev:2" {
		t.Errorf("stored template image = %v, want the updated ghcr.io/acme/dev:2", img)
	}

	if err := NewWorkspaceTemplates().Ensure(ctx, newDispatcher("ghcr.io/acme/dev:2")); err != nil {
		t.Fatalf("Ensure after restart: %v", err)
	}
	if got, want := api.takeRequests(), []string{"GET " + path + "/" + name, "PUT " + path + "/" + name}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after restart requests = %v, want %v", got, want)
	}
}

// TestWorkspaceTemplatesEnsureReportsAPIError: a failed write is returned and
// not remembered, so the next tick tries again.
func TestWorkspaceTemplatesEnsureReportsAPIError(t *testing.T) {
	var calls int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"kind":"Status","code":403,"reason":"Forbidden"}`))
	}))
	defer ts.Close()
	d := &JobDispatcher{
		Client: newTestClient(t, ts.URL), Namespace: "agentloop", LoopName: "acme",
		Template: workspaceTestTemplate(), AgentloopBinary: "/agentloop-bin/agentloop",
	}
	w := NewWorkspaceTemplates()
	if err := w.Ensure(context.Background(), d); err == nil {
		t.Fatal("expected the 403 to be returned")
	}
	if err := w.Ensure(context.Background(), d); err == nil {
		t.Fatal("expected the retry to hit the API and fail again")
	}
	if calls != 2 {
		t.Errorf("API calls = %d, want 2 (a failed write must not be cached)", calls)
	}
}
