package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/agent"
)

// TestBuildWorkerPodSpecLeavesTemplateUntouched: the template is shared by
// every run of a loop, so building one run's Pod must never write into it.
func TestBuildWorkerPodSpecLeavesTemplateUntouched(t *testing.T) {
	for _, devcontainer := range []bool{false, true} {
		tmpl := PodSpec{
			"restartPolicy": "Never",
			"containers":    []any{map[string]any{"name": "worker", "image": "img:1"}},
		}
		before, err := json.Marshal(tmpl)
		if err != nil {
			t.Fatal(err)
		}
		in := workerPodInput{
			Template:            tmpl,
			LoopName:            "acme",
			AgentloopBinary:     "/usr/local/bin/agentloop",
			Devcontainer:        devcontainer,
			WorkerImage:         "ghcr.io/acme/dev:1",
			EnvbuilderImage:     DefaultEnvbuilderImage,
			EnvbuilderCacheRepo: DefaultEnvbuilderCacheRepo,
			Issue:               agent.Issue{Number: 42},
			Spec:                agent.StartSpec{Config: &agent.Config{Agent: "claude"}, Session: "s"},
			GRPC:                &GRPCWorkerConfig{RepoURL: "https://forge/acme.git", HeadBranch: "main", Endpoint: "rs:9090", Token: "t"},
		}
		first := buildWorkerPodSpec(context.Background(), in)
		second := buildWorkerPodSpec(context.Background(), in)
		after, err := json.Marshal(tmpl)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before, after) {
			t.Errorf("devcontainer=%v: template was mutated:\nbefore %s\nafter  %s", devcontainer, before, after)
		}
		if !reflect.DeepEqual(first, second) {
			t.Errorf("devcontainer=%v: two builds from the same input differ", devcontainer)
		}
		if _, ok := first["terminationGracePeriodSeconds"]; !ok {
			t.Errorf("devcontainer=%v: grpc worker Pod has no terminationGracePeriodSeconds", devcontainer)
		}
	}
}

// TestWarnUndeliveredFileSecrets: a devcontainer worker does not get its
// "-files" Secrets, so their existence must be logged (issue #1330).
func TestWarnUndeliveredFileSecrets(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/namespaces/agentloop/secrets/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/agentloop-repo-acme-files") {
			_, _ = w.Write([]byte(`{"kind":"PartialObjectMetadata","metadata":{"name":"agentloop-repo-acme-files"}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"kind":"Status","code":404,"reason":"NotFound"}`))
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop", LoopName: "acme"}
	d.warnUndeliveredFileSecrets(context.Background(), 42)

	out := buf.String()
	if !strings.Contains(out, "NOT delivered to a devcontainer worker") {
		t.Fatalf("no #1330 warning logged, got: %q", out)
	}
	if !strings.Contains(out, "agentloop-repo-acme-files") {
		t.Errorf("warning does not name the present Secret: %q", out)
	}

	buf.Reset()
	mux2 := http.NewServeMux()
	mux2.HandleFunc("/api/v1/namespaces/agentloop/secrets/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"kind":"Status","code":404,"reason":"NotFound"}`))
	})
	ts2 := httptest.NewServer(mux2)
	defer ts2.Close()
	d.Client = newTestClient(t, ts2.URL)
	d.warnUndeliveredFileSecrets(context.Background(), 42)
	if buf.Len() != 0 {
		t.Errorf("logged although no -files Secret exists: %q", buf.String())
	}
}
