package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
)

// TestBuildWorkerPodSpecLeavesTemplateUntouched: the template is shared by
// every run of a loop, so building one run's Pod must never write into it, and
// the same input must always build the same Pod.
func TestBuildWorkerPodSpecLeavesTemplateUntouched(t *testing.T) {
	grpc := &GRPCWorkerConfig{RepoURL: "https://forge/acme.git", HeadBranch: "main", Endpoint: "rs:9090"}
	modes := []struct {
		name         string
		devcontainer bool
		grpc         *GRPCWorkerConfig
	}{
		{name: "plain"},
		{name: "plain-grpc", grpc: grpc},
		{name: "devcontainer", devcontainer: true},
		{name: "devcontainer-grpc", devcontainer: true, grpc: grpc},
	}
	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			tmpl := PodSpec{
				// A template that asks for the token (or names the leader's
				// ServiceAccount and leaves automount at its default) must
				// still build a worker without one (issue #1541).
				"automountServiceAccountToken": true,
				"serviceAccountName":           "agentloop",
				"restartPolicy":                "Never",
				"initContainers":               []any{map[string]any{"name": "prep", "command": []any{"/bin/true"}}},
				"containers": []any{map[string]any{
					"name":  "worker",
					"image": "img:1",
					"env":   []any{map[string]any{"name": "FROM_TEMPLATE", "value": "1"}},
					"volumeMounts": []any{
						map[string]any{"name": "ro-config", "mountPath": "/etc/agentloop", "readOnly": true},
					},
				}},
				"volumes": []any{map[string]any{"name": "ro-config", "configMap": map[string]any{"name": "cfg"}}},
			}
			before, err := json.Marshal(tmpl)
			if err != nil {
				t.Fatal(err)
			}
			in := workerPodInput{
				podEnv: podEnv{
					Template:            tmpl,
					LoopName:            "acme",
					AgentloopBinary:     "/usr/local/bin/agentloop",
					Devcontainer:        m.devcontainer,
					WorkerImage:         "ghcr.io/acme/dev:1",
					EnvbuilderImage:     DefaultEnvbuilderImage,
					EnvbuilderCacheRepo: "registry.example/acme/devcontainer-cache",
					GRPC:                m.grpc,
				},
				Issue:             agent.Issue{Number: 42},
				Spec:              agent.StartSpec{Config: &agent.Config{Agent: "claude"}, Session: "s"},
				RunStoreTokenSecs: 3600,
			}
			first, err := buildWorkerPodSpec(context.Background(), in)
			if err != nil {
				t.Fatal(err)
			}
			second, err := buildWorkerPodSpec(context.Background(), in)
			if err != nil {
				t.Fatal(err)
			}
			after, err := json.Marshal(tmpl)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Errorf("template was mutated:\nbefore %s\nafter  %s", before, after)
			}
			if !reflect.DeepEqual(first, second) {
				t.Error("two builds from the same input differ")
			}
			if first["automountServiceAccountToken"] != false {
				t.Errorf("automountServiceAccountToken = %v, want false: a worker runs an untrusted agent", first["automountServiceAccountToken"])
			}
			_, hasGrace := first["terminationGracePeriodSeconds"]
			if hasGrace != (m.grpc != nil) {
				t.Errorf("terminationGracePeriodSeconds present = %v, want %v (grpc worker only)", hasGrace, m.grpc != nil)
			}
		})
	}
}

// TestBuildWorkerPodSpecRejectsUncopyableTemplate: a template that cannot be
// deep-copied must fail the build rather than be written into.
func TestBuildWorkerPodSpecRejectsUncopyableTemplate(t *testing.T) {
	tmpl := PodSpec{"containers": []any{map[string]any{"name": "worker", "bad": make(chan int)}}}
	if _, err := buildWorkerPodSpec(context.Background(), workerPodInput{podEnv: podEnv{Template: tmpl}}); err == nil {
		t.Fatal("expected an error for an un-JSON-able template, got nil")
	}
}

// captureSlog routes the default slog logger into a buffer for one test. Tests
// in this package do not run in parallel, so swapping the default is safe.
func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// secretServer fakes the Secret metadata GETs: present names answer 200,
// failing names answer 500, everything else 404.
func secretServer(t *testing.T, present, failing []string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/namespaces/agentloop/secrets/", func(w http.ResponseWriter, r *http.Request) {
		name := filepath.Base(r.URL.Path)
		for _, f := range failing {
			if name == f {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
		}
		for _, p := range present {
			if name == p {
				_, _ = w.Write([]byte(`{"kind":"PartialObjectMetadata","metadata":{"name":"` + name + `"}}`))
				return
			}
		}
		http.Error(w, `{"kind":"Status","code":404,"reason":"NotFound"}`, http.StatusNotFound)
	})
	mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "wrong method", http.StatusMethodNotAllowed)
			return
		}
		var j Job
		if err := json.NewDecoder(r.Body).Decode(&j); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(j)
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts
}

// TestWarnUndeliveredFileSecrets: a devcontainer worker does not get its
// "-files" Secrets, so their existence must be logged (issue #1330); a failed
// probe is logged too, and nothing is logged when no such Secret exists.
func TestWarnUndeliveredFileSecrets(t *testing.T) {
	cases := []struct {
		name    string
		present []string
		failing []string
		want    []string
	}{
		{name: "present", present: []string{"agentloop-repo-acme-files"}, want: []string{"NOT delivered to a devcontainer worker", "agentloop-repo-acme-files"}},
		{name: "probe-fails", failing: []string{"agentloop-worker-files"}, want: []string{"could not check for -files Secrets"}},
		{name: "none"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureSlog(t)
			ts := secretServer(t, tc.present, tc.failing)
			d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop", LoopName: "acme"}
			d.warnUndeliveredFileSecrets(context.Background(), 42)
			out := buf.String()
			if len(tc.want) == 0 && out != "" {
				t.Fatalf("logged although no -files Secret exists: %q", out)
			}
			for _, w := range tc.want {
				if !strings.Contains(out, w) {
					t.Errorf("log missing %q, got: %q", w, out)
				}
			}
		})
	}
}

// TestStartWarnsUndeliveredFileSecretsInDevcontainerModeOnly: Start must run
// the #1330 check for devcontainer workers (which skip the -files volumes) and
// must not for plain workers (which mount them).
func TestStartWarnsUndeliveredFileSecretsInDevcontainerModeOnly(t *testing.T) {
	for _, devcontainer := range []bool{true, false} {
		name := "plain"
		if devcontainer {
			name = "devcontainer"
		}
		t.Run(name, func(t *testing.T) {
			buf := captureSlog(t)
			ts := secretServer(t, []string{"agentloop-repo-acme-files"}, nil)
			d := &JobDispatcher{
				Client:          newTestClient(t, ts.URL),
				Namespace:       "agentloop",
				LoopName:        "acme",
				AgentloopBinary: "/usr/local/bin/agentloop",
				Template: PodSpec{
					"restartPolicy": "Never",
					"containers":    []any{map[string]any{"name": "worker", "image": "img:1"}},
				},
				Devcontainer: devcontainer,
				WorkerImage:  "ghcr.io/acme/dev:1",
				PollInterval: time.Second,
				liveCache:    newLiveCache(),
			}
			runDir := t.TempDir()
			spec := agent.StartSpec{
				Config:     &agent.Config{Agent: "claude", Timeout: 1800},
				Session:    "agentloop-acme-issue-42",
				PromptPath: filepath.Join(runDir, "prompt.md"),
				OutputPath: filepath.Join(runDir, "output.json"),
				StderrPath: filepath.Join(runDir, "stderr"),
			}
			if _, err := d.Start(context.Background(), agent.Issue{Number: 42}, spec); err != nil {
				t.Fatalf("Start: %v", err)
			}
			warned := strings.Contains(buf.String(), "NOT delivered to a devcontainer worker")
			if warned != devcontainer {
				t.Errorf("#1330 warning logged = %v, want %v; log: %q", warned, devcontainer, buf.String())
			}
		})
	}
}

// TestDevcontainerCloneRepoGetsForgeToken: clone-repo's git credential helper
// reads the forge token from its environment, so a devcontainer worker must
// hand it the worker container's token (a template GITHUB_TOKEN secretKeyRef,
// the production shape) and "-env" Secrets, or a private repo cannot be
// cloned. Other worker env stays off clone-repo.
func TestDevcontainerCloneRepoGetsForgeToken(t *testing.T) {
	tokenRef := map[string]any{"name": "GITHUB_TOKEN", "valueFrom": map[string]any{
		"secretKeyRef": map[string]any{"name": "agentloop-secrets", "key": "GITHUB_TOKEN"},
	}}
	tmpl := PodSpec{
		"restartPolicy": "Never",
		"containers": []any{map[string]any{
			"name":  "worker",
			"image": "img:1",
			"env": []any{
				tokenRef,
				map[string]any{"name": "OTHER", "value": "x"},
			},
		}},
	}
	in := workerPodInput{
		podEnv: podEnv{
			Template:            tmpl,
			LoopName:            "acme",
			AgentloopBinary:     "/usr/local/bin/agentloop",
			Devcontainer:        true,
			WorkerImage:         "ghcr.io/acme/dev:1",
			EnvbuilderImage:     DefaultEnvbuilderImage,
			EnvbuilderCacheRepo: "registry.example/acme/devcontainer-cache",
			GRPC:                &GRPCWorkerConfig{RepoURL: "https://forge/acme.git", HeadBranch: "main", Endpoint: "rs:9090", CredentialHelper: "!/usr/local/bin/agentloop git-credential"},
		},
		Issue:             agent.Issue{Number: 42},
		Spec:              agent.StartSpec{Config: &agent.Config{Agent: "claude"}, Session: "s", CloneDir: "/data/agentloop/acme/issues/42"},
		RunStoreTokenSecs: 3600,
	}
	spec, err := buildWorkerPodSpec(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	clone := containerByName(t, spec, "initContainers", "clone-repo")
	env, _ := json.Marshal(clone["env"])
	if want, _ := json.Marshal([]any{tokenRef}); !bytes.Equal(env, want) {
		t.Errorf("clone-repo env = %s, want only the forge token %s", env, want)
	}
	c0 := spec["containers"].([]any)[0].(map[string]any)
	gotFrom, _ := json.Marshal(clone["envFrom"])
	wantFrom, _ := json.Marshal(c0["envFrom"])
	if len(c0["envFrom"].([]any)) == 0 || !bytes.Equal(gotFrom, wantFrom) {
		t.Errorf("clone-repo envFrom = %s, want the worker's %s", gotFrom, wantFrom)
	}
}

// TestShareCloneCredentialsWithoutCloneRepo: a Pod without clone-repo (plain
// mode, where the worker clones itself) is left as it is.
func TestShareCloneCredentialsWithoutCloneRepo(t *testing.T) {
	spec := PodSpec{
		"initContainers": []any{map[string]any{"name": "prep"}},
		"containers": []any{map[string]any{"name": "worker", "env": []any{
			map[string]any{"name": "GITHUB_TOKEN", "value": "t"},
		}, "envFrom": []any{map[string]any{"secretRef": map[string]any{"name": "s"}}}}},
	}
	shareCloneCredentials(spec)
	if prep := spec["initContainers"].([]any)[0].(map[string]any); len(prep) != 1 {
		t.Errorf("prep init container changed: %v", prep)
	}
}

// TestWorkspaceCloneRepoGetsNoTemplateForgeToken: a workspace drops the
// template's Secrets (workspaceEnv) before clone-repo copies the worker
// container's credentials, so the agents' GITHUB_TOKEN never reaches a
// developer's workspace through clone-repo.
func TestWorkspaceCloneRepoGetsNoTemplateForgeToken(t *testing.T) {
	env := podEnv{
		Template: PodSpec{
			"restartPolicy": "Never",
			"containers": []any{map[string]any{"name": "worker", "image": "img:1", "env": []any{
				map[string]any{"name": "GITHUB_TOKEN", "valueFrom": map[string]any{
					"secretKeyRef": map[string]any{"name": "agentloop-secrets", "key": "GITHUB_TOKEN"},
				}},
			}}},
		},
		LoopName:        "acme",
		AgentloopBinary: "/usr/local/bin/agentloop",
		Devcontainer:    true,
		WorkerImage:     "ghcr.io/acme/dev:1",
		EnvbuilderImage: DefaultEnvbuilderImage,
		GRPC:            &GRPCWorkerConfig{RepoURL: "https://forge/acme.git", HeadBranch: "main", Endpoint: "rs:9090"},
	}
	spec, err := buildWorkspacePodSpec(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(spec); bytes.Contains(b, []byte("agentloop-secrets")) {
		t.Errorf("workspace references the template's agentloop-secrets: %s", b)
	}
	clone := containerByName(t, spec, "initContainers", "clone-repo")
	if from, _ := json.Marshal(clone["envFrom"]); !bytes.Contains(from, []byte("agentloop-workspace-env")) {
		t.Errorf("clone-repo envFrom = %s, want the workspace's own -env Secrets", from)
	}
}

// TestCloneEnvIndexes: clone-repo gets the forge-token entries and whatever
// they interpolate via $(NAME), transitively and in the worker's order, and
// nothing else.
func TestCloneEnvIndexes(t *testing.T) {
	env := []any{
		map[string]any{"name": "PAT_PART", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": "s", "key": "k"}}},
		map[string]any{"name": "GH_PAT", "value": "ghp_$(PAT_PART)"},
		map[string]any{"name": "OTHER", "value": "x"},
		map[string]any{"name": "GITHUB_TOKEN", "value": "$(GH_PAT)"},
		map[string]any{"name": "UNRELATED", "value": "$(OTHER)"},
	}
	if got, want := cloneEnvIndexes(env), []int{0, 1, 3}; !reflect.DeepEqual(got, want) {
		t.Errorf("cloneEnvIndexes = %v, want %v", got, want)
	}
	if got := cloneEnvIndexes([]any{map[string]any{"name": "OTHER", "value": "x"}}); len(got) != 0 {
		t.Errorf("no token: cloneEnvIndexes = %v, want none", got)
	}
}
