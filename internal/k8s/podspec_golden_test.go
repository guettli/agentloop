package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// TestWorkerJobGolden pins the complete worker Job manifest JobDispatcher.Start
// creates, for every worker mode. It is the safety net for moving Pod-spec
// assembly out of Start (saas plan #1516, step A1): the refactor must not
// change a single field. Regenerate on an intended change with
//
//	UPDATE_GOLDEN=1 go test ./internal/k8s -run TestWorkerJobGolden
//
// and review the diff of testdata/worker-job/*.json like any other code.
func TestWorkerJobGolden(t *testing.T) {
	grpc := &GRPCWorkerConfig{
		RepoURL:          "https://forge.example/acme/acme.git",
		HeadBranch:       "main",
		CredentialHelper: "!/usr/local/bin/agentloop git-credential",
		Endpoint:         "agentloop-runstore.agentloop.svc:9090",
	}
	// A template shaped like the production Job-template ConfigMap: an
	// initContainer and a second container without images (filled from
	// DefaultImage), volumes, imagePullSecrets and a pod securityContext.
	richTemplate := func() PodSpec {
		return PodSpec{
			"restartPolicy":      "Never",
			"serviceAccountName": "agentloop-worker",
			"securityContext":    map[string]any{"fsGroup": float64(1000)},
			"imagePullSecrets":   []any{map[string]any{"name": "ghcr"}},
			"initContainers": []any{map[string]any{
				"name":    "prep",
				"command": []any{"/bin/true"},
			}},
			"containers": []any{
				map[string]any{
					"name": "worker",
					"env":  []any{map[string]any{"name": "FROM_TEMPLATE", "value": "1"}},
					"volumeMounts": []any{
						map[string]any{"name": "data", "mountPath": "/data"},
						map[string]any{"name": "ro-config", "mountPath": "/etc/agentloop", "readOnly": true},
					},
				},
			},
			"volumes": []any{
				map[string]any{"name": "data", "persistentVolumeClaim": map[string]any{"claimName": "repo-data"}},
				map[string]any{"name": "ro-config", "configMap": map[string]any{"name": "agentloop-config"}},
			},
		}
	}

	// tracedCtx carries a fixed span context and installs the W3C propagator,
	// so the worker's TRACEPARENT env var is deterministic and pinned too.
	tracedCtx := func(t *testing.T) context.Context {
		prev := otel.GetTextMapPropagator()
		otel.SetTextMapPropagator(propagation.TraceContext{})
		t.Cleanup(func() { otel.SetTextMapPropagator(prev) })
		sc := trace.NewSpanContext(trace.SpanContextConfig{
			TraceID:    trace.TraceID{0x4b, 0xf9, 0x2f, 0x35, 0x77, 0xb3, 0x4d, 0xa6, 0xa3, 0xce, 0x92, 0x9d, 0x0e, 0x0e, 0x47, 0x36},
			SpanID:     trace.SpanID{0x00, 0xf0, 0x67, 0xaa, 0x0b, 0xa9, 0x02, 0xb7},
			TraceFlags: trace.FlagsSampled,
		})
		return trace.ContextWithSpanContext(context.Background(), sc)
	}

	cases := []struct {
		name string
		d    func() *JobDispatcher
		kind string
		ctx  func(t *testing.T) context.Context
	}{
		{name: "plain", d: func() *JobDispatcher {
			return &JobDispatcher{Template: richTemplate(), DefaultImage: "ghcr.io/guettli/agentloop:v0.0.1"}
		}},
		{name: "plain-worker-image", d: func() *JobDispatcher {
			return &JobDispatcher{Template: richTemplate(), DefaultImage: "ghcr.io/guettli/agentloop:v0.0.1", WorkerImage: "ghcr.io/acme/dev:1"}
		}},
		{name: "plain-answer-kind", kind: agent.KindAnswer, d: func() *JobDispatcher {
			return &JobDispatcher{Template: richTemplate(), DefaultImage: "ghcr.io/guettli/agentloop:v0.0.1"}
		}},
		{name: "grpc", d: func() *JobDispatcher {
			return &JobDispatcher{Template: richTemplate(), DefaultImage: "ghcr.io/guettli/agentloop:v0.0.1", GRPC: grpc}
		}},
		{name: "devcontainer", d: func() *JobDispatcher {
			return &JobDispatcher{Template: richTemplate(), DefaultImage: "ghcr.io/guettli/agentloop:v0.0.1", Devcontainer: true, WorkerImage: "ghcr.io/acme/dev:1"}
		}},
		{name: "devcontainer-grpc", d: func() *JobDispatcher {
			return &JobDispatcher{Template: richTemplate(), DefaultImage: "ghcr.io/guettli/agentloop:v0.0.1", Devcontainer: true, WorkerImage: "ghcr.io/acme/dev:1", GRPC: grpc}
		}},
		// Forge token from the leader (#1623): the mode env on the worker,
		// and clone-repo gets the RunStore token mount and env.
		{name: "devcontainer-grpc-leader-token", d: func() *JobDispatcher {
			g := *grpc
			g.ForgeTokenFromLeader = true
			return &JobDispatcher{Template: richTemplate(), DefaultImage: "ghcr.io/guettli/agentloop:v0.0.1", Devcontainer: true, WorkerImage: "ghcr.io/acme/dev:1", GRPC: &g}
		}},
		{name: "grpc-leader-token", d: func() *JobDispatcher {
			g := *grpc
			g.ForgeTokenFromLeader = true
			return &JobDispatcher{Template: richTemplate(), DefaultImage: "ghcr.io/guettli/agentloop:v0.0.1", GRPC: &g}
		}},
		{name: "devcontainer-custom-envbuilder", d: func() *JobDispatcher {
			return &JobDispatcher{Template: richTemplate(), DefaultImage: "ghcr.io/guettli/agentloop:v0.0.1", Devcontainer: true, WorkerImage: "ghcr.io/acme/dev:1",
				EnvbuilderImage: "registry.example/envbuilder:9.9.9", EnvbuilderCacheRepo: "registry.example/acme/devcontainer-cache"}
		}},
		{name: "plain-traced", ctx: tracedCtx, d: func() *JobDispatcher {
			return &JobDispatcher{Template: richTemplate(), DefaultImage: "ghcr.io/guettli/agentloop:v0.0.1"}
		}},
		{name: "devcontainer-traced", ctx: tracedCtx, d: func() *JobDispatcher {
			return &JobDispatcher{Template: richTemplate(), DefaultImage: "ghcr.io/guettli/agentloop:v0.0.1", Devcontainer: true, WorkerImage: "ghcr.io/acme/dev:1"}
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var created []byte
			mux := http.NewServeMux()
			mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					http.Error(w, "wrong method", http.StatusMethodNotAllowed)
					return
				}
				var buf bytes.Buffer
				if _, err := buf.ReadFrom(r.Body); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				created = buf.Bytes()
				_, _ = w.Write(created)
			})
			ts := httptest.NewServer(mux)
			defer ts.Close()

			d := tc.d()
			d.Client = newTestClient(t, ts.URL)
			d.Namespace = "agentloop"
			d.LoopName = "acme"
			d.AgentloopBinary = "/usr/local/bin/agentloop"
			d.PollInterval = time.Second
			d.liveCache = newLiveCache()

			root := t.TempDir()
			runDir := filepath.Join(root, "acme", "issues", "42.meta", "run-20260101T000000Z")
			if err := os.MkdirAll(runDir, 0o755); err != nil {
				t.Fatal(err)
			}
			spec := agent.StartSpec{
				Config:     &agent.Config{Agent: "claude", Timeout: 1800},
				Session:    "agentloop-acme-issue-42-code",
				Kind:       tc.kind,
				CloneDir:   "/data/agentloop/acme/issues/42",
				PromptPath: filepath.Join(runDir, "prompt.md"),
				OutputPath: filepath.Join(runDir, "output.json"),
				StderrPath: filepath.Join(runDir, "stderr"),
			}
			issue := agent.Issue{Number: 42, Title: "Fix the widget", URL: "https://forge.example/acme/acme/issues/42"}
			ctx := context.Background()
			if tc.ctx != nil {
				ctx = tc.ctx(t)
			}
			if _, err := d.Start(ctx, issue, spec); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if created == nil {
				t.Fatal("Start created no Job")
			}

			var v any
			if err := json.Unmarshal(created, &v); err != nil {
				t.Fatalf("decode created Job: %v", err)
			}
			got, err := json.MarshalIndent(v, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			got = append(bytes.ReplaceAll(got, []byte(root), []byte("$ROOT")), '\n')

			golden := filepath.Join("testdata", "worker-job", tc.name+".json")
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
				t.Errorf("worker Job for %s differs from %s:\n%s", tc.name, golden, lineDiff(string(want), string(got)))
			}
		})
	}
}

// lineDiff is a minimal line-oriented diff for golden failures: it prints the
// first differing line with a little context, enough to see what moved.
func lineDiff(want, got string) string {
	w := strings.Split(want, "\n")
	g := strings.Split(got, "\n")
	for i := 0; i < len(w) || i < len(g); i++ {
		var wl, gl string
		if i < len(w) {
			wl = w[i]
		}
		if i < len(g) {
			gl = g[i]
		}
		if wl != gl {
			return "line " + strconv.Itoa(i+1) + ":\n  want: " + wl + "\n  got:  " + gl
		}
	}
	return "(no line difference; trailing bytes differ)"
}
