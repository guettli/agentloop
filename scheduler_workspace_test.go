package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/k8s"
)

// fakeDaemonAPI answers the calls schedulerDispatcherFactory and
// NewJobDispatcher make (template ConfigMap, RBAC preflight, own Pod) and
// records SandboxTemplate requests, answering them with sandboxStatus.
type fakeDaemonAPI struct {
	mu            sync.Mutex
	sandboxStatus int
	sandboxCalls  []string
}

func (f *fakeDaemonAPI) handler(t *testing.T) http.Handler {
	t.Helper()
	podSpec, err := json.Marshal(map[string]any{
		"restartPolicy": "Never",
		"containers":    []any{map[string]any{"name": "worker", "image": "ghcr.io/guettli/agentloop:v0.0.1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/namespaces/agentloop/configmaps/agentloop-job-template", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"pod-spec.json": string(podSpec)}})
	})
	mux.HandleFunc("/apis/authorization.k8s.io/v1/selfsubjectaccessreviews", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"status": map[string]any{"allowed": true}})
	})
	mux.HandleFunc("/apis/apps/v1/namespaces/agentloop/deployments/agentloop", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"metadata":{"name":"agentloop","uid":"deploy-uid"}}`))
	})
	mux.HandleFunc("/apis/extensions.agents.x-k8s.io/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.sandboxCalls = append(f.sandboxCalls, r.Method+" "+r.URL.Path)
		status := f.sandboxStatus
		f.mu.Unlock()
		if r.Method == http.MethodGet && status == http.StatusOK {
			status = http.StatusNotFound // not there yet: Ensure then creates it
		}
		w.WriteHeader(status)
		if status == http.StatusOK {
			// A created object, as the API server returns it: the warm pool's
			// owner reference needs the template's UID.
			_, _ = w.Write([]byte(`{"metadata":{"uid":"uid-1"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"kind":"Status","code":` + strconv.Itoa(status) + `}`))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// Own-Pod lookup (ResolveOwnImage) and anything else: not found.
		http.Error(w, `{"kind":"Status","code":404}`, http.StatusNotFound)
	})
	return mux
}

func (f *fakeDaemonAPI) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sandboxCalls...)
}

func newFakeDaemon(t *testing.T, sandboxStatus int) (*fakeDaemonAPI, *k8s.Client) {
	t.Helper()
	api := &fakeDaemonAPI{sandboxStatus: sandboxStatus}
	ts := httptest.NewServer(api.handler(t))
	t.Cleanup(ts.Close)
	return api, &k8s.Client{BaseURL: ts.URL, Token: "t", Namespace: "agentloop", HTTPClient: &http.Client{Timeout: 2 * time.Second}}
}

// TestSchedulerFactoryEnsuresWorkspaceTemplate: with --workspace-templates the
// per-loop dispatcher factory writes the loop's SandboxTemplate; without it,
// it never talks to the agent-sandbox API (#1516, A2).
func TestSchedulerFactoryEnsuresWorkspaceTemplate(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		name := "disabled"
		if enabled {
			name = "enabled"
		}
		t.Run(name, func(t *testing.T) {
			api, client := newFakeDaemon(t, http.StatusOK)
			factory, err := schedulerDispatcherFactory(context.Background(), client, schedulerOpts{
				JobTemplate:              "agentloop-job-template",
				WorkerBinary:             "/agentloop-bin/agentloop",
				WorkspaceTemplates:       enabled,
				WorkspaceOwnerDeployment: "agentloop",
			})
			if err != nil {
				t.Fatalf("factory: %v", err)
			}
			if _, err := factory(minimalRepo("acme")); err != nil {
				t.Fatalf("build dispatcher: %v", err)
			}
			calls := api.calls()
			if !enabled {
				if len(calls) != 0 {
					t.Fatalf("agent-sandbox API called although --workspace-templates is off: %v", calls)
				}
				return
			}
			// The template, then the pool workspaces are claimed from (B1).
			want := []string{
				"GET /apis/extensions.agents.x-k8s.io/v1beta1/namespaces/agentloop/sandboxtemplates/agentloop-workspace-acme",
				"POST /apis/extensions.agents.x-k8s.io/v1beta1/namespaces/agentloop/sandboxtemplates",
				"GET /apis/extensions.agents.x-k8s.io/v1beta1/namespaces/agentloop/sandboxwarmpools/agentloop-workspace-acme",
				"POST /apis/extensions.agents.x-k8s.io/v1beta1/namespaces/agentloop/sandboxwarmpools",
			}
			if fmt.Sprint(calls) != fmt.Sprint(want) {
				t.Fatalf("agent-sandbox requests = %v, want %v", calls, want)
			}
		})
	}
}

// TestSchedulerFactoryToleratesWorkspaceTemplateFailure: a SandboxTemplate
// that cannot be written (here: RBAC missing) must not stop the loop's agents.
func TestSchedulerFactoryToleratesWorkspaceTemplateFailure(t *testing.T) {
	api, client := newFakeDaemon(t, http.StatusForbidden)
	factory, err := schedulerDispatcherFactory(context.Background(), client, schedulerOpts{
		JobTemplate:              "agentloop-job-template",
		WorkerBinary:             "/agentloop-bin/agentloop",
		WorkspaceTemplates:       true,
		WorkspaceOwnerDeployment: "agentloop",
	})
	if err != nil {
		t.Fatalf("factory: %v", err)
	}
	d, err := factory(minimalRepo("acme"))
	if err != nil {
		t.Fatalf("a failed workspace template must not fail the dispatcher: %v", err)
	}
	if d == nil {
		t.Fatal("no dispatcher returned")
	}
	if calls := api.calls(); len(calls) == 0 || !strings.HasPrefix(calls[0], "GET ") {
		t.Fatalf("expected the factory to try the SandboxTemplate, got %v", calls)
	}
}

// TestSchedulerFactoryNeedsWorkspaceOwner: the templates' owner, the daemon's
// Deployment, is resolved once at start; if it is unset or cannot be read the
// daemon does not start, rather than write templates without an owner (#1553).
func TestSchedulerFactoryNeedsWorkspaceOwner(t *testing.T) {
	for _, owner := range []string{"", "missing"} {
		t.Run("owner="+owner, func(t *testing.T) {
			api, client := newFakeDaemon(t, http.StatusOK)
			_, err := schedulerDispatcherFactory(context.Background(), client, schedulerOpts{
				JobTemplate:              "agentloop-job-template",
				WorkerBinary:             "/agentloop-bin/agentloop",
				WorkspaceTemplates:       true,
				WorkspaceOwnerDeployment: owner,
			})
			if err == nil {
				t.Fatal("factory started without the templates' owner")
			}
			if calls := api.calls(); len(calls) != 0 {
				t.Fatalf("agent-sandbox API called without an owner: %v", calls)
			}
		})
	}
}

// TestSchedulerFactoryWiresPrebuild: --devcontainer-prebuild gives every
// dispatcher the same Prebuilds, and the cache repo and Secret flags reach
// each dispatcher (#1516, A3).
func TestSchedulerFactoryWiresPrebuild(t *testing.T) {
	_, client := newFakeDaemon(t, http.StatusOK)
	factory, err := schedulerDispatcherFactory(context.Background(), client, schedulerOpts{
		JobTemplate:           "agentloop-job-template",
		WorkerBinary:          "/agentloop-bin/agentloop",
		DevcontainerPrebuild:  true,
		EnvbuilderCacheRepo:   "registry.example:5000/agentloop-devcontainer",
		EnvbuilderCacheSecret: "agentloop-zot-push",
	})
	if err != nil {
		t.Fatalf("factory: %v", err)
	}
	var first *k8s.Prebuilds
	for _, name := range []string{"acme", "other"} {
		d, err := factory(minimalRepo(name))
		if err != nil {
			t.Fatalf("build dispatcher: %v", err)
		}
		jd := d.(*k8s.JobDispatcher)
		if jd.EnvbuilderCacheRepo != "registry.example:5000/agentloop-devcontainer" || jd.EnvbuilderCacheSecret != "agentloop-zot-push" {
			t.Errorf("%s: cache repo %q secret %q", name, jd.EnvbuilderCacheRepo, jd.EnvbuilderCacheSecret)
		}
		if jd.Prebuilds == nil || (first != nil && jd.Prebuilds != first) {
			t.Errorf("%s: Prebuilds %p, want one shared instance", name, jd.Prebuilds)
		}
		first = jd.Prebuilds
	}
}
