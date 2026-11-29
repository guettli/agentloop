package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
	"github.com/guettli/agentloop/internal/devcontainersshd"
)

// workspaceTestTemplate is shaped like the production Job-template ConfigMap:
// a prep-data init container (whose mkdir list depends on the run's paths), a
// /data volume, a read-only mount, imagePullSecrets and a pod securityContext.
func workspaceTestTemplate() PodSpec {
	return PodSpec{
		"restartPolicy":      "Never",
		"serviceAccountName": "agentloop",
		"hostNetwork":        true,
		"securityContext":    map[string]any{"runAsUser": float64(1000), "fsGroup": float64(1000)},
		"imagePullSecrets":   []any{map[string]any{"name": "registry-pull"}},
		"tolerations":        []any{map[string]any{"key": "virtual-node.liqo.io/not-allowed", "operator": "Exists", "effect": "NoExecute"}},
		"initContainers": []any{
			map[string]any{"name": "inject-agentloop", "command": []any{"cp", "/usr/local/bin/agentloop", "/agentloop-bin/"}},
			map[string]any{"name": "prep-data", "command": []any{"/bin/true"}},
			// An init container with the fleet Secret, sharing /data with the
			// shell (the contrib template's doctor init does this).
			map[string]any{
				"name":         "doctor",
				"command":      []any{"/agentloop-bin/agentloop", "doctor"},
				"envFrom":      []any{map[string]any{"secretRef": map[string]any{"name": "agentloop-secrets"}}},
				"volumeMounts": []any{map[string]any{"name": "data", "mountPath": "/data"}},
			},
		},
		"containers": []any{map[string]any{
			"name": "worker",
			// As in production: the fleet Secret (forge tokens, SOPS age key,
			// …) and a secretKeyRef env var come from the template itself; a
			// ConfigMap ref and plain values must survive into a workspace.
			"envFrom": []any{
				map[string]any{"secretRef": map[string]any{"name": "agentloop-secrets"}},
				map[string]any{"configMapRef": map[string]any{"name": "agentloop-worker-config"}},
			},
			"env": []any{
				map[string]any{"name": "HOME", "value": "/data/home"},
				map[string]any{"name": "OTLP_JWT", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": "agentloop-otlp-jwt", "key": "OTLP_JWT"}}},
				map[string]any{"name": "OTEL_EXPORTER_OTLP_HEADERS", "value": "Authorization=Bearer $(OTLP_JWT)"},
			},
			"volumeMounts": []any{
				map[string]any{"name": "data", "mountPath": "/data"},
				map[string]any{"name": "bin", "mountPath": "/agentloop-bin"},
				map[string]any{"name": "cache", "mountPath": "/cache"},
				map[string]any{"name": "ssh", "mountPath": "/data/home/.ssh", "readOnly": true},
				map[string]any{"name": "token", "mountPath": "/var/run/token", "readOnly": true},
			},
		}, map[string]any{
			// A sidecar shares localhost and volumes with the shell.
			"name":            "sidecar",
			"image":           "registry.example/sidecar:1",
			"env":             []any{map[string]any{"name": "SIDECAR_KEY", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": "agentloop-sidecar", "key": "k"}}}},
			"securityContext": map[string]any{"privileged": true, "capabilities": map[string]any{"add": []any{"SYS_ADMIN", "CHOWN", "cap_net_admin", "cap_setuid", "NET_RAW", "ALL", 7}, "drop": []any{"ALL"}}},
			"volumeDevices":   []any{map[string]any{"name": "disk", "devicePath": "/dev/xvda"}},
			"volumeMounts":    []any{map[string]any{"name": "repo-data", "mountPath": "/repo-data"}},
		}},
		"volumes": []any{
			map[string]any{"name": "data", "emptyDir": map[string]any{}},
			map[string]any{"name": "bin", "emptyDir": map[string]any{}},
			map[string]any{"name": "cache", "hostPath": map[string]any{"path": "/var/cache/agentloop", "type": "DirectoryOrCreate"}},
			map[string]any{"name": "ssh", "secret": map[string]any{"secretName": "agentloop-ssh"}},
			map[string]any{"name": "token", "projected": map[string]any{"sources": []any{map[string]any{"serviceAccountToken": map[string]any{"path": "token"}}}}},
			map[string]any{"name": "repo-data", "persistentVolumeClaim": map[string]any{"claimName": "repo-data"}},
			map[string]any{"name": "vault", "csi": map[string]any{"driver": "secrets-store.csi.k8s.io"}},
			map[string]any{"name": "disk", "persistentVolumeClaim": map[string]any{"claimName": "block"}},
			map[string]any{"name": "cfg", "configMap": map[string]any{"name": "agentloop-worker-config"}},
		},
	}
}

// templateSecretNames are the Secrets the test template references itself,
// plus the worker convention Secrets; none may appear anywhere in a workspace.
var templateSecretNames = []string{
	"agentloop-secrets", "agentloop-otlp-jwt", "agentloop-sidecar", "agentloop-ssh", "serviceAccountToken", "$(OTLP_JWT)",
	"agentloop-worker-env", "agentloop-worker-files", "agentloop-repo-acme-env", "agentloop-repo-acme-files",
	"persistentVolumeClaim", "secrets-store.csi.k8s.io", "hostNetwork", "privileged", "SYS_ADMIN", "cap_net_admin", "NET_RAW", "volumeDevices",
}

var workspaceTestGRPC = &GRPCWorkerConfig{
	RepoURL:          "https://forge.example/acme/acme.git",
	HeadBranch:       "main",
	CredentialHelper: "!/agentloop-bin/agentloop git-credential",
	Endpoint:         "agentloop-runstore.agentloop.svc:9090",
}

func workspaceTestEnvs() map[string]podEnv {
	base := func() podEnv {
		return podEnv{
			Template:            workspaceTestTemplate(),
			LoopName:            "acme",
			AgentloopBinary:     "/agentloop-bin/agentloop",
			DefaultImage:        "ghcr.io/guettli/agentloop:v0.0.1",
			EnvbuilderImage:     DefaultEnvbuilderImage,
			EnvbuilderCacheRepo: "registry.example/acme/devcontainer-cache",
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
//   - the prep-data and clone-repo init commands use the workspace's paths,
//   - no Secret the template itself references on container[0],
//   - hostPath volumes are emptyDirs of the same name,
//   - no mounted ServiceAccount token, restartPolicy Always,
//   - devcontainer: no layer cache (no push credential, no cache env) and no
//     RunStore env on the clone-repo init container.
func workerAsWorkspace(t *testing.T, worker PodSpec, env podEnv) PodSpec {
	t.Helper()
	spec, err := deepCopyPodSpec(worker)
	if err != nil {
		t.Fatal(err)
	}
	delete(spec, "terminationGracePeriodSeconds")
	spec["automountServiceAccountToken"] = false
	// A workspace never talks to the RunStore, so it has none of the worker's
	// RunStore token plumbing (injectRunStoreToken).
	stripRunStoreToken(spec)
	spec["restartPolicy"] = "Always"
	for i, raw := range spec["volumes"].([]any) {
		if v := raw.(map[string]any); v["hostPath"] != nil {
			spec["volumes"].([]any)[i] = map[string]any{"name": v["name"], "emptyDir": map[string]any{}}
		}
	}
	// The template's own Secret refs, in every container and init container,
	// and its secret/projected volumes with their mounts.
	templateVolumes := map[string]bool{}
	var vols []any
	for _, raw := range spec["volumes"].([]any) {
		v := raw.(map[string]any)
		convention := v["secret"] != nil && strings.HasPrefix(v["name"].(string), "agentloop-secret-")
		allowed := v["emptyDir"] != nil || v["configMap"] != nil || v["image"] != nil
		if !convention && !allowed {
			templateVolumes[v["name"].(string)] = true
			continue
		}
		vols = append(vols, v)
	}
	spec["volumes"] = vols
	delete(spec, "hostNetwork")
	for _, key := range []string{"initContainers", "containers"} {
		for i, raw := range spec[key].([]any) {
			c := raw.(map[string]any)
			if c["name"] == "worker" && key == "containers" && i == 0 {
				// container[0]'s convention envFrom refs are handled below.
				var kept []any
				for _, r := range c["envFrom"].([]any) {
					ref, _ := r.(map[string]any)["secretRef"].(map[string]any)
					if ref != nil && ref["name"] == "agentloop-secrets" {
						continue
					}
					kept = append(kept, r)
				}
				c["envFrom"] = kept
			} else if ef, ok := c["envFrom"].([]any); ok {
				var kept []any
				for _, r := range ef {
					if r.(map[string]any)["secretRef"] == nil {
						kept = append(kept, r)
					}
				}
				c["envFrom"] = kept
				if len(kept) == 0 {
					delete(c, "envFrom")
				}
			}
			if envs, ok := c["env"].([]any); ok {
				var kept []any
				for _, r := range envs {
					e := r.(map[string]any)
					if from, _ := e["valueFrom"].(map[string]any); from != nil && from["secretKeyRef"] != nil {
						continue
					}
					if v, _ := e["value"].(string); strings.Contains(v, "$(OTLP_JWT)") {
						continue
					}
					kept = append(kept, r)
				}
				c["env"] = kept
			}
			if mounts, ok := c["volumeMounts"].([]any); ok {
				var kept []any
				for _, r := range mounts {
					if templateVolumes[r.(map[string]any)["name"].(string)] {
						continue
					}
					kept = append(kept, r)
				}
				c["volumeMounts"] = kept
			}
			delete(c, "volumeDevices")
			if sc, ok := c["securityContext"].(map[string]any); ok {
				delete(sc, "privileged")
				if caps, ok := sc["capabilities"].(map[string]any); ok {
					// Only the sidecar adds capabilities; of its list, the
					// runtime defaults survive in their original spelling.
					caps["add"] = []any{"CHOWN", "cap_setuid"}
				}
			}
		}
	}
	containers := spec["containers"].([]any)
	c0 := containers[0].(map[string]any)
	var initContainers []any
	var cloneInit map[string]any
	for _, raw := range spec["initContainers"].([]any) {
		ic := raw.(map[string]any)
		switch ic["name"] {
		case "envbuilder-docker-config":
			continue // layer-cache credential: worker only
		case "clone-repo":
			// Its env and envFrom are the worker container's forge
			// credentials (shareCloneCredentials), set from c0 below.
			delete(ic, "env")
			delete(ic, "envFrom")
			cloneInit = ic
		}
		initContainers = append(initContainers, ic)
	}
	spec["initContainers"] = initContainers

	if env.Devcontainer {
		var kept []any
		for _, raw := range c0["env"].([]any) {
			e := raw.(map[string]any)
			switch name := e["name"].(string); {
			case strings.HasPrefix(name, "AGENTLOOP_ISSUE_"), strings.HasPrefix(name, "RUNSTORE_"):
				continue
			case name == "ENVBUILDER_CACHE_REPO", name == "ENVBUILDER_PUSH_IMAGE", name == "ENVBUILDER_EXIT_ON_PUSH_FAILURE", name == "DOCKER_CONFIG":
				continue
			case name == "ENVBUILDER_INIT_SCRIPT":
				e["value"] = "export HOME='/data/home'; exec " + shellJoin(workspaceArgv())
			case name == "ENVBUILDER_WORKSPACE_FOLDER":
				e["value"] = workspaceCloneDir
			}
			kept = append(kept, e)
		}
		// The sshd feature's root step (#1516 A4).
		c0["env"] = append(kept, envVar("ENVBUILDER_SETUP_SCRIPT", workspaceSetupScript))
	} else {
		argv := workspaceArgv()
		c0["command"] = []any{argv[0]}
		var args []any
		for _, a := range argv[1:] {
			args = append(args, a)
		}
		c0["args"] = args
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
	// The worker convention Secrets become the workspace's own levels, and the
	// issue level goes. ConfigMap refs stay.
	asWorkspaceLevel := func(name string) string {
		name = strings.Replace(name, "agentloop-worker-", "agentloop-workspace-", 1)
		return strings.Replace(name, "agentloop-repo-acme-", "agentloop-workspace-repo-acme-", 1)
	}
	var envFrom []any
	for _, raw := range c0["envFrom"].([]any) {
		ref, _ := raw.(map[string]any)["secretRef"].(map[string]any)
		if ref != nil && issueLevel(ref["name"].(string)) {
			continue
		}
		if ref != nil {
			ref["name"] = asWorkspaceLevel(ref["name"].(string))
		}
		envFrom = append(envFrom, raw)
	}
	c0["envFrom"] = envFrom
	if cloneInit != nil {
		shareCloneCredentials(spec)
	}
	for _, raw := range spec["volumes"].([]any) {
		if sec, ok := raw.(map[string]any)["secret"].(map[string]any); ok {
			sec["secretName"] = asWorkspaceLevel(sec["secretName"].(string))
		}
	}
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
	// The workspace's sshd port (#1516 A4).
	ports, _ := c0["ports"].([]any)
	c0["ports"] = append(ports, map[string]any{"name": workspaceSSHPortName, "containerPort": int64(devcontainersshd.Port), "protocol": "TCP"})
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
				RunStoreTokenSecs: 3600,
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
		})
	}
}

// TestWorkspaceCarriesNoFleetCredentials: a developer gets a shell in the
// workspace and the template is stored long-lived, so in no mode may the
// workspace carry the RunStore token, a Secret the template references
// itself, the layer-cache push credential, a ServiceAccount token, or a
// hostPath shared with the agents on the node.
func TestWorkspaceCarriesNoFleetCredentials(t *testing.T) {
	for name, env := range workspaceTestEnvs() {
		t.Run(name, func(t *testing.T) {
			spec, err := buildWorkspacePodSpec(context.Background(), env)
			if err != nil {
				t.Fatal(err)
			}
			all, err := json.Marshal(spec)
			if err != nil {
				t.Fatal(err)
			}
			forbidden := append([]string{"RUNSTORE_", "runstore-token", "hostPath", ghcrPullSecretName, "DOCKER_CONFIG"}, templateSecretNames...)
			for _, f := range forbidden {
				// A Secret name counts as a whole JSON string: "agentloop-ssh"
				// must not match the workspace's agentloop-sshd launcher.
				needle := f
				if strings.HasPrefix(f, "agentloop-") {
					needle = `"` + f + `"`
				}
				if strings.Contains(string(all), needle) {
					t.Errorf("workspace PodSpec contains %q", f)
				}
			}
			if spec["automountServiceAccountToken"] != false {
				t.Errorf("automountServiceAccountToken = %v, want false", spec["automountServiceAccountToken"])
			}
		})
	}
}

// TestWorkspaceEnvLeavesLoopEnvUntouched: deriving the workspace environment
// must not write into the loop's template, which worker Jobs keep using.
func TestWorkspaceEnvLeavesLoopEnvUntouched(t *testing.T) {
	env := workspaceTestEnvs()["devcontainer-grpc"]
	before, err := json.Marshal(env.Template)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := buildWorkspacePodSpec(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	after, err := json.Marshal(env.Template)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("loop template was mutated:\nbefore %s\nafter  %s", before, after)
	}
	if env.EnvbuilderCacheRepo == "" {
		t.Error("loop env lost its layer-cache repo")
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
			// As Ensure writes it: data and home on PVCs (#1551).
			WorkspaceStorage{Class: "liqo"}.apply(tmpl)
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

// fakeSandboxTemplateAPI is a minimal endpoint for agent-sandbox objects: it
// stores one object per path (collection + "/" + name), bumps resourceVersion
// on writes and records every request.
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
		name := r.URL.Path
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
			meta["uid"] = "uid-" + itoaRV(f.rv)
			f.objects[r.URL.Path+"/"+meta["name"].(string)] = body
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
	pools := "/apis/extensions.agents.x-k8s.io/v1beta1/namespaces/agentloop/sandboxwarmpools"
	tpl := path + "/" + name
	pool := pools + "/" + WorkspacePoolName("acme")
	ctx := context.Background()
	w := NewWorkspaceTemplates(WorkspaceStorage{}, testWorkspaceOwner)

	if err := w.Ensure(ctx, newDispatcher("ghcr.io/acme/dev:1")); err != nil {
		t.Fatalf("first Ensure: %v", err)
	}
	if got, want := api.takeRequests(), []string{"GET " + tpl, "POST " + path, "GET " + pool, "POST " + pools}; !reflect.DeepEqual(got, want) {
		t.Fatalf("first Ensure requests = %v, want %v", got, want)
	}
	poolSpec, _ := json.Marshal(api.objects[pool]["spec"])
	if string(poolSpec) != `{"replicas":0,"sandboxTemplateRef":{"name":"`+name+`"}}` {
		t.Errorf("warm pool spec = %s, want no replicas and the loop's template", poolSpec)
	}
	ownerJSON := `{"apiVersion":"apps/v1","kind":"Deployment","name":"agentloop","uid":"deploy-uid"}`
	if owners, _ := json.Marshal(api.objects[tpl]["metadata"].(map[string]any)["ownerReferences"]); string(owners) != "["+ownerJSON+"]" {
		t.Errorf("template owners = %s, want the daemon's Deployment", owners)
	}
	tplUID := api.objects[tpl]["metadata"].(map[string]any)["uid"].(string)
	wantOwner := `[{"apiVersion":"extensions.agents.x-k8s.io/v1beta1","kind":"SandboxTemplate","name":"` + name + `","uid":"` + tplUID + `"}]`
	if owners, _ := json.Marshal(api.objects[pool]["metadata"].(map[string]any)["ownerReferences"]); string(owners) != wantOwner {
		t.Errorf("warm pool owners = %s, want the template %s", owners, wantOwner)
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
	if got, want := api.takeRequests(), []string{"GET " + tpl, "PUT " + tpl}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changed Ensure requests = %v, want %v (the pool was written already)", got, want)
	}
	stored := api.objects[tpl]
	img := stored["spec"].(map[string]any)["podTemplate"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)["image"]
	if img != "ghcr.io/acme/dev:2" {
		t.Errorf("stored template image = %v, want the updated ghcr.io/acme/dev:2", img)
	}

	// Another writer's metadata must survive our update.
	api.mu.Lock()
	meta := api.objects[tpl]["metadata"].(map[string]any)
	meta["annotations"] = map[string]any{"example.com/owner": "someone-else"}
	meta["finalizers"] = []any{"example.com/finalizer"}
	meta["labels"].(map[string]any)["example.com/team"] = "ide"
	// A template from before #1553 owned by an earlier Deployment of the same
	// name gets the current one; other owners stay.
	meta["ownerReferences"] = []any{
		map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": "agentloop", "uid": "old-deploy-uid"},
		map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "name": "other", "uid": "cm-uid"},
	}
	api.mu.Unlock()

	// A pool from before owner references, or owned by an earlier template of
	// the same name, gets the current template; other owners stay.
	api.mu.Lock()
	api.objects[pool]["metadata"].(map[string]any)["ownerReferences"] = []any{
		map[string]any{"apiVersion": "extensions.agents.x-k8s.io/v1beta1", "kind": "SandboxTemplate", "name": name, "uid": "old-uid"},
		map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "name": "other", "uid": "cm-uid"},
		map[string]any{"apiVersion": "other.example.com/v1", "kind": "SandboxTemplate", "name": name, "uid": "foreign-uid"},
	}
	api.mu.Unlock()

	if err := NewWorkspaceTemplates(WorkspaceStorage{}, testWorkspaceOwner).Ensure(ctx, newDispatcher("ghcr.io/acme/dev:2")); err != nil {
		t.Fatalf("Ensure after restart: %v", err)
	}
	owners, _ := json.Marshal(api.objects[pool]["metadata"].(map[string]any)["ownerReferences"])
	if want := `[{"apiVersion":"v1","kind":"ConfigMap","name":"other","uid":"cm-uid"},` +
		`{"apiVersion":"other.example.com/v1","kind":"SandboxTemplate","name":"` + name + `","uid":"foreign-uid"},` + wantOwner[1:]; string(owners) != want {
		t.Errorf("pool owners after restart = %s, want %s", owners, want)
	}
	if got, want := api.takeRequests(), []string{"GET " + tpl, "PUT " + tpl, "GET " + pool, "PUT " + pool}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after restart requests = %v, want %v", got, want)
	}
	meta = api.objects[tpl]["metadata"].(map[string]any)
	if meta["annotations"].(map[string]any)["example.com/owner"] != "someone-else" {
		t.Errorf("update dropped another writer's annotation: %v", meta)
	}
	if fin, _ := meta["finalizers"].([]any); len(fin) != 1 {
		t.Errorf("update dropped another writer's finalizer: %v", meta)
	}
	if owners, _ := json.Marshal(meta["ownerReferences"]); string(owners) != `[{"apiVersion":"v1","kind":"ConfigMap","name":"other","uid":"cm-uid"},`+ownerJSON+"]" {
		t.Errorf("template owners after restart = %s, want the other owner and the current Deployment", owners)
	}
	labels := meta["labels"].(map[string]any)
	if labels["example.com/team"] != "ide" || labels["app.kubernetes.io/name"] != "agentloop-workspace" {
		t.Errorf("labels after update = %v, want ours plus the foreign one", labels)
	}
}

// TestWorkspaceTemplatesEnsureRecreatedTemplate: a template deleted and
// re-created while the daemon runs has a new UID, and garbage collection took
// its pool with the old one, so the pool is written again, owned by the new
// template.
func TestWorkspaceTemplatesEnsureRecreatedTemplate(t *testing.T) {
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
	path := "/apis/extensions.agents.x-k8s.io/v1beta1/namespaces/agentloop/sandboxtemplates"
	pools := "/apis/extensions.agents.x-k8s.io/v1beta1/namespaces/agentloop/sandboxwarmpools"
	tpl := path + "/" + WorkspaceTemplateName("acme")
	pool := pools + "/" + WorkspacePoolName("acme")
	ctx := context.Background()
	w := NewWorkspaceTemplates(WorkspaceStorage{}, testWorkspaceOwner)
	if err := w.Ensure(ctx, newDispatcher("ghcr.io/acme/dev:1")); err != nil {
		t.Fatalf("first Ensure: %v", err)
	}
	oldUID := api.objects[tpl]["metadata"].(map[string]any)["uid"]

	// Someone deletes the template; garbage collection deletes the pool.
	api.mu.Lock()
	delete(api.objects, tpl)
	delete(api.objects, pool)
	api.mu.Unlock()
	api.takeRequests()

	if err := w.Ensure(ctx, newDispatcher("ghcr.io/acme/dev:2")); err != nil {
		t.Fatalf("Ensure after the template was deleted: %v", err)
	}
	if got, want := api.takeRequests(), []string{"GET " + tpl, "POST " + path, "GET " + pool, "POST " + pools}; !reflect.DeepEqual(got, want) {
		t.Fatalf("requests = %v, want %v (template and pool re-created)", got, want)
	}
	newUID := api.objects[tpl]["metadata"].(map[string]any)["uid"]
	if newUID == oldUID {
		t.Fatalf("re-created template kept UID %v", oldUID)
	}
	owner := api.objects[pool]["metadata"].(map[string]any)["ownerReferences"].([]any)[0].(map[string]any)
	if owner["uid"] != newUID {
		t.Errorf("re-created pool owner UID = %v, want the new template's %v", owner["uid"], newUID)
	}
}

var testWorkspaceOwner = OwnerReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "agentloop", UID: "deploy-uid"}

// TestResolveWorkspaceOwner: the owner is the named Deployment in the
// daemon's namespace, with its UID; a missing name, a failed read or a
// response without UID is an error.
func TestResolveWorkspaceOwner(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apis/apps/v1/namespaces/agentloop/deployments/agentloop":
			_, _ = w.Write([]byte(`{"metadata":{"name":"agentloop","uid":"deploy-uid"}}`))
		case "/apis/apps/v1/namespaces/agentloop/deployments/no-uid":
			_, _ = w.Write([]byte(`{"metadata":{"name":"no-uid"}}`))
		default:
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"kind":"Status","code":403,"reason":"Forbidden"}`))
		}
	}))
	defer ts.Close()
	client := newTestClient(t, ts.URL)
	ctx := context.Background()
	got, err := ResolveWorkspaceOwner(ctx, client, "agentloop", "agentloop")
	if err != nil {
		t.Fatalf("ResolveWorkspaceOwner: %v", err)
	}
	if got != testWorkspaceOwner {
		t.Errorf("owner = %+v, want %+v", got, testWorkspaceOwner)
	}
	for _, name := range []string{"", "forbidden", "no-uid"} {
		if _, err := ResolveWorkspaceOwner(ctx, client, "agentloop", name); err == nil {
			t.Errorf("ResolveWorkspaceOwner(%q) succeeded, want an error", name)
		}
	}
}

// TestApplySandboxTemplateRequiresUID: a response without metadata.uid is an
// error, since the warm pool could not be given an owner.
func TestApplySandboxTemplateRequiresUID(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"kind":"Status","code":404,"reason":"NotFound"}`))
			return
		}
		_, _ = w.Write([]byte(`{"metadata":{"name":"x"}}`))
	}))
	defer ts.Close()
	want := &sandboxTemplate{Metadata: ObjectMeta{Name: "x", Namespace: "agentloop"}}
	_, err := applySandboxTemplate(context.Background(), newTestClient(t, ts.URL), want)
	if err == nil || !strings.Contains(err.Error(), "no metadata.uid") {
		t.Fatalf("err = %v, want a missing-UID error", err)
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
	w := NewWorkspaceTemplates(WorkspaceStorage{}, testWorkspaceOwner)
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

// TestDropHostAccessKeepsDefaultCapabilities: added capabilities are filtered
// to the PSS-baseline set, in containers and init containers alike, matching
// with or without CAP_ and in any case; NET_RAW, ALL and non-strings go.
func TestDropHostAccessKeepsDefaultCapabilities(t *testing.T) {
	caps := func(add ...any) map[string]any {
		return map[string]any{"securityContext": map[string]any{"capabilities": map[string]any{"add": add, "drop": []any{"ALL"}}}}
	}
	spec := PodSpec{
		"initContainers": []any{caps("CHOWN"), caps("SYS_ADMIN", "NET_RAW", "ALL", 7)},
		"containers":     []any{caps("cap_chown", "CAP_SETUID", "Kill", "cap_net_admin")},
	}
	dropHostAccess(spec)
	got := func(key string, i int) any {
		c := spec[key].([]any)[i].(map[string]any)
		return c["securityContext"].(map[string]any)["capabilities"].(map[string]any)["add"]
	}
	if a := got("initContainers", 0); !reflect.DeepEqual(a, []any{"CHOWN"}) {
		t.Errorf("init container 0 add = %v, want [CHOWN]", a)
	}
	if a := got("initContainers", 1); a != nil {
		t.Errorf("init container 1 add = %v, want none (SYS_ADMIN, NET_RAW, ALL and a non-string all go)", a)
	}
	if a := got("containers", 0); !reflect.DeepEqual(a, []any{"cap_chown", "CAP_SETUID", "Kill"}) {
		t.Errorf("container add = %v, want [cap_chown CAP_SETUID Kill]", a)
	}
}

// TestWorkspaceSSHPortAndSetupScript: the sshd port is declared once, also
// when the template already has it, and the sshd root step runs before a
// setup script the template already has (#1516 A4).
func TestWorkspaceSSHPortAndSetupScript(t *testing.T) {
	env := workspaceTestEnvs()["devcontainer-grpc"]
	c0 := env.Template["containers"].([]any)[0].(map[string]any)
	c0["ports"] = []any{map[string]any{"name": "ssh", "containerPort": int64(2222)}}
	c0["env"] = append(c0["env"].([]any), map[string]any{"name": "ENVBUILDER_SETUP_SCRIPT", "value": "echo mine"})
	spec, err := buildWorkspacePodSpec(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	ws := spec["containers"].([]any)[0].(map[string]any)
	if ports := ws["ports"].([]any); len(ports) != 1 {
		t.Errorf("ports = %v, want the template's one", ports)
	}
	var setup []string
	for _, raw := range ws["env"].([]any) {
		if e := raw.(map[string]any); e["name"] == "ENVBUILDER_SETUP_SCRIPT" {
			setup = append(setup, e["value"].(string))
		}
	}
	if len(setup) != 1 || setup[0] != workspaceSetupScript+"; echo mine" {
		t.Errorf("ENVBUILDER_SETUP_SCRIPT = %q, want ours then the template's", setup)
	}
}

// TestWorkspaceTemplatesEnsurePoolFailure: a pool that cannot be written (no
// RBAC yet) is retried on its own; the written template is not rewritten.
func TestWorkspaceTemplatesEnsurePoolFailure(t *testing.T) {
	api := &fakeSandboxTemplateAPI{objects: map[string]map[string]any{}}
	inner := api.handler(t)
	denyPools := true
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if denyPools && strings.Contains(r.URL.Path, "/sandboxwarmpools") {
			api.mu.Lock()
			api.requests = append(api.requests, r.Method+" "+r.URL.Path)
			api.mu.Unlock()
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"kind":"Status","code":403,"reason":"Forbidden"}`))
			return
		}
		inner(w, r)
	}))
	defer ts.Close()
	d := &JobDispatcher{
		Client: newTestClient(t, ts.URL), Namespace: "agentloop", LoopName: "acme",
		Template: workspaceTestTemplate(), AgentloopBinary: "/agentloop-bin/agentloop",
		DefaultImage: "ghcr.io/guettli/agentloop:v0.0.1", GRPC: workspaceTestGRPC,
	}
	w := NewWorkspaceTemplates(WorkspaceStorage{}, testWorkspaceOwner)
	ctx := context.Background()
	if err := w.Ensure(ctx, d); err == nil {
		t.Fatal("Ensure without pool RBAC: want an error")
	}
	api.takeRequests()
	if err := w.Ensure(ctx, d); err == nil {
		t.Fatal("second Ensure without pool RBAC: want an error")
	}
	for _, r := range api.takeRequests() {
		if strings.Contains(r, "/sandboxtemplates") {
			t.Errorf("template rewritten while only the pool failed: %s", r)
		}
	}
	denyPools = false
	if err := w.Ensure(ctx, d); err != nil {
		t.Fatalf("Ensure once the pool may be written: %v", err)
	}
}

func TestWorkspaceStorageApply(t *testing.T) {
	tmpl := func(volumes ...any) *sandboxTemplate {
		return &sandboxTemplate{Spec: sandboxTemplateSpec{PodTemplate: sandboxPodTemplate{Spec: PodSpec{"volumes": volumes}}}}
	}
	emptyDir := func(name string) map[string]any { return map[string]any{"name": name, "emptyDir": map[string]any{}} }
	names := func(t *sandboxTemplate) []string {
		var out []string
		for _, raw := range t.Spec.PodTemplate.Spec["volumes"].([]any) {
			out = append(out, fmt.Sprint(raw.(map[string]any)["name"]))
		}
		return out
	}

	// data becomes a PVC; home, bin, cache stay; the original slice is not
	// rewritten in place.
	orig := []any{emptyDir("home"), emptyDir("data"), emptyDir("bin")}
	tp := tmpl(orig...)
	WorkspaceStorage{}.apply(tp)
	if got := strings.Join(names(tp), ","); got != "home,bin" {
		t.Errorf("volumes %s", got)
	}
	if len(tp.Spec.VolumeClaimTemplates) != 1 || tp.Spec.VolumeClaimTemplates[0].Metadata.Name != "data" {
		t.Fatalf("vcts %+v", tp.Spec.VolumeClaimTemplates)
	}
	spec := tp.Spec.VolumeClaimTemplates[0].Spec
	if _, ok := spec["storageClassName"]; ok {
		t.Error("empty class must leave storageClassName unset (cluster default)")
	}
	if fmt.Sprint(spec["resources"]) != "map[requests:map[storage:10Gi]]" || tp.Spec.FailedPodPolicy != "Recreate" {
		t.Errorf("spec %v policy %q", spec, tp.Spec.FailedPodPolicy)
	}
	if orig[1].(map[string]any)["name"] != "data" {
		t.Error("input slice modified")
	}

	tp = tmpl(emptyDir("data"))
	WorkspaceStorage{Class: "liqo", DataSize: "20Gi"}.apply(tp)
	if s := tp.Spec.VolumeClaimTemplates[0].Spec; s["storageClassName"] != "liqo" || fmt.Sprint(s["resources"]) != "map[requests:map[storage:20Gi]]" {
		t.Errorf("class/size: %v", s)
	}

	// Disabled, a data volume that is not an emptyDir, no data volume: no PVC.
	for name, tp := range map[string]*sandboxTemplate{
		"disabled":  tmpl(emptyDir("data")),
		"not empty": tmpl(map[string]any{"name": "data", "configMap": map[string]any{"name": "x"}}),
		"no data":   tmpl(emptyDir("bin")),
	} {
		st := WorkspaceStorage{Disabled: name == "disabled"}
		st.apply(tp)
		if len(tp.Spec.VolumeClaimTemplates) != 0 || len(names(tp)) != 1 || tp.Spec.FailedPodPolicy != "Recreate" {
			t.Errorf("%s: vcts %v volumes %v", name, tp.Spec.VolumeClaimTemplates, names(tp))
		}
	}
}

func TestWorkspaceStorageValidate(t *testing.T) {
	for _, ok := range []string{"", "10Gi", "500M", "1.5Gi", "1e9", "100"} {
		if err := (WorkspaceStorage{DataSize: ok}).Validate(); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"10G i", "10GB", "ten", "-1Gi", "10gi"} {
		if err := (WorkspaceStorage{DataSize: bad}).Validate(); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// stripRunStoreToken removes what injectRunStoreToken adds: both volumes, the
// copying init container and container 0's mount.
func stripRunStoreToken(spec PodSpec) {
	isTokenVolume := func(name any) bool { return name == runStoreTokenVolume || name == runStoreTokenSourceVolume }
	var vols []any
	for _, raw := range spec["volumes"].([]any) {
		if !isTokenVolume(raw.(map[string]any)["name"]) {
			vols = append(vols, raw)
		}
	}
	spec["volumes"] = vols
	var inits []any
	for _, raw := range spec["initContainers"].([]any) {
		if raw.(map[string]any)["name"] != "runstore-token" {
			inits = append(inits, raw)
		}
	}
	spec["initContainers"] = inits
	c0 := spec["containers"].([]any)[0].(map[string]any)
	var mounts []any
	for _, raw := range c0["volumeMounts"].([]any) {
		if !isTokenVolume(raw.(map[string]any)["name"]) {
			mounts = append(mounts, raw)
		}
	}
	c0["volumeMounts"] = mounts
}
