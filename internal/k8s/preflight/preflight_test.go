package preflight

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/k8s"
)

// fakeAPIServer mimics just enough of the Kubernetes API to answer the
// existence probes preflight makes: GET /api/v1/namespaces/<ns>/configmaps/<n>
// and the same for secrets. configmaps and secrets are maps the test populates;
// secretType lets a test set the dockerconfigjson type on a pull secret.
type fakeAPIServer struct {
	configmaps    map[string]bool
	secrets       map[string]string // name -> type ("" → not present)
	requestedURLs []string
}

func newFakeAPIServer() *fakeAPIServer {
	return &fakeAPIServer{
		configmaps: map[string]bool{},
		secrets:    map[string]string{},
	}
}

func (f *fakeAPIServer) handler(t *testing.T) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		f.requestedURLs = append(f.requestedURLs, r.URL.Path)
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/"), "/")
		if len(parts) != 3 {
			http.Error(w, "bad path", http.StatusBadRequest)
			return
		}
		kind, name := parts[1], parts[2]
		switch kind {
		case "configmaps":
			if f.configmaps[name] {
				_ = json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]any{"name": name}})
				return
			}
			writeAPIError(w, http.StatusNotFound, "configmap "+name+" not found")
		case "secrets":
			typ, ok := f.secrets[name]
			if !ok {
				writeAPIError(w, http.StatusNotFound, "secret "+name+" not found")
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"metadata": map[string]any{"name": name},
				"type":     typ,
			})
		default:
			http.Error(w, "bad kind", http.StatusBadRequest)
		}
	})
	return mux
}

func writeAPIError(w http.ResponseWriter, code int, msg string) {
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(k8s.APIError{Code: code, Reason: "NotFound", Message: msg, Status: "Failure"})
}

func newClient(t *testing.T, baseURL string) *k8s.Client {
	t.Helper()
	return &k8s.Client{
		BaseURL:    baseURL,
		Token:      "test",
		Namespace:  "agentloop",
		HTTPClient: &http.Client{Timeout: 2 * time.Second},
	}
}

// TestMissingConfigMapVolumeFails reproduces the exact #203 shape: the worker
// template mounts a ConfigMap that does not exist in the namespace. Preflight
// must surface a Fail check naming the missing ConfigMap.
func TestMissingConfigMapVolumeFails(t *testing.T) {
	srv := newFakeAPIServer()
	// agentloop-secrets exists; agentloop-loop does NOT (the #203 bug).
	srv.secrets["agentloop-secrets"] = "Opaque"
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()

	tmpl := k8s.PodSpec{
		"containers": []any{
			map[string]any{
				"name":  "worker",
				"image": "ghcr.io/guettli/agentloop:latest",
				"envFrom": []any{
					map[string]any{"secretRef": map[string]any{"name": "agentloop-secrets"}},
				},
				"env": []any{
					map[string]any{"name": "HOME", "value": "/home/agentloop"},
				},
				"volumeMounts": []any{
					map[string]any{"name": "loop", "mountPath": "/loop"},
					map[string]any{"name": "home", "mountPath": "/home/agentloop"},
				},
			},
		},
		"volumes": []any{
			map[string]any{"name": "loop", "configMap": map[string]any{"name": "agentloop-loop"}},
			map[string]any{"name": "home", "emptyDir": map[string]any{}},
		},
	}
	rep := Run(context.Background(), newClient(t, ts.URL), Options{
		Namespace:       "agentloop",
		LoopName:        "acme",
		Template:        tmpl,
		AgentloopBinary: "/usr/local/bin/agentloop",
		Acpx:            &agent.Config{Agent: "claude"},
	})
	if !rep.HasFailures() {
		t.Fatalf("expected at least one failing check; got %+v", rep)
	}
	if !hasFailureMatching(rep, "agentloop-loop") {
		t.Errorf("expected a failure naming the missing ConfigMap agentloop-loop; got %+v", rep)
	}
}

// TestAllReferencedResourcesPresentPasses is the happy path: every ConfigMap
// and Secret the template names is present, image is on a public registry,
// HOME is on a Secret-backed volume.
func TestAllReferencedResourcesPresentPasses(t *testing.T) {
	srv := newFakeAPIServer()
	srv.configmaps["agentloop-loop"] = true
	srv.secrets["agentloop-secrets"] = "Opaque"
	srv.secrets["agentloop-credentials"] = "Opaque"
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()

	tmpl := k8s.PodSpec{
		"containers": []any{
			map[string]any{
				"name":  "worker",
				"image": "ghcr.io/guettli/agentloop:latest",
				"envFrom": []any{
					map[string]any{"secretRef": map[string]any{"name": "agentloop-secrets"}},
				},
				"env": []any{
					map[string]any{"name": "HOME", "value": "/home/agentloop"},
				},
				"volumeMounts": []any{
					map[string]any{"name": "loop", "mountPath": "/loop"},
					map[string]any{"name": "home", "mountPath": "/home/agentloop"},
				},
			},
		},
		"volumes": []any{
			map[string]any{"name": "loop", "configMap": map[string]any{"name": "agentloop-loop"}},
			map[string]any{"name": "home", "secret": map[string]any{"secretName": "agentloop-credentials"}},
		},
	}
	rep := Run(context.Background(), newClient(t, ts.URL), Options{
		Namespace:       "agentloop",
		LoopName:        "acme",
		Template:        tmpl,
		AgentloopBinary: "/usr/local/bin/agentloop",
		Acpx:            &agent.Config{Agent: "claude"},
	})
	if rep.HasFailures() {
		var b bytes.Buffer
		rep.Print(&b)
		t.Fatalf("expected no failures; got:\n%s", b.String())
	}
}

// TestPrivateImageWithoutPullSecretFails: a non-public registry without any
// imagePullSecrets[] entry must fail.
func TestPrivateImageWithoutPullSecretFails(t *testing.T) {
	srv := newFakeAPIServer()
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()
	tmpl := k8s.PodSpec{
		"containers": []any{
			map[string]any{"name": "worker", "image": "registry.example.com/private/agentloop:latest"},
		},
	}
	rep := Run(context.Background(), newClient(t, ts.URL), Options{
		Namespace: "agentloop", LoopName: "acme", Template: tmpl,
	})
	if !rep.HasFailures() {
		t.Fatalf("expected fail for private image without pull secret; got %+v", rep)
	}
	if !hasFailureMatching(rep, "imagePullSecrets") {
		t.Errorf("expected mention of imagePullSecrets in failure; got %+v", rep)
	}
}

// TestPrivateImageWithPullSecretPasses: pull secret is named in the template
// and exists with the right type.
func TestPrivateImageWithPullSecretPasses(t *testing.T) {
	srv := newFakeAPIServer()
	srv.secrets["regcred"] = "kubernetes.io/dockerconfigjson"
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()
	tmpl := k8s.PodSpec{
		"imagePullSecrets": []any{map[string]any{"name": "regcred"}},
		"containers": []any{
			map[string]any{"name": "worker", "image": "registry.example.com/private/agentloop:latest"},
		},
	}
	rep := Run(context.Background(), newClient(t, ts.URL), Options{
		Namespace: "agentloop", LoopName: "acme", Template: tmpl,
	})
	if rep.HasFailures() {
		var b bytes.Buffer
		rep.Print(&b)
		t.Fatalf("expected no failures; got:\n%s", b.String())
	}
}

// TestImagePullSecretMissingFails: pull secret is named but does not exist.
func TestImagePullSecretMissingFails(t *testing.T) {
	srv := newFakeAPIServer()
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()
	tmpl := k8s.PodSpec{
		"imagePullSecrets": []any{map[string]any{"name": "regcred"}},
		"containers": []any{
			map[string]any{"name": "worker", "image": "registry.example.com/private/agentloop:latest"},
		},
	}
	rep := Run(context.Background(), newClient(t, ts.URL), Options{
		Namespace: "agentloop", LoopName: "acme", Template: tmpl,
	})
	if !rep.HasFailures() {
		t.Fatalf("expected fail for missing pull secret; got %+v", rep)
	}
	if !hasFailureMatching(rep, "regcred") {
		t.Errorf("expected failure to name the missing secret regcred; got %+v", rep)
	}
}

// TestHomeOnBareEmptyDirFails: HOME mounted on an emptyDir that nothing seeds
// is a Fail because the agent will not find its credentials.
func TestHomeOnBareEmptyDirFails(t *testing.T) {
	srv := newFakeAPIServer()
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()
	tmpl := k8s.PodSpec{
		"containers": []any{
			map[string]any{
				"name":  "worker",
				"image": "ghcr.io/guettli/agentloop:latest",
				"env": []any{
					map[string]any{"name": "HOME", "value": "/home/agentloop"},
				},
				"volumeMounts": []any{
					map[string]any{"name": "home", "mountPath": "/home/agentloop"},
				},
			},
		},
		"volumes": []any{
			map[string]any{"name": "home", "emptyDir": map[string]any{}},
		},
	}
	rep := Run(context.Background(), newClient(t, ts.URL), Options{
		Namespace: "agentloop", LoopName: "acme", Template: tmpl,
		Acpx: &agent.Config{Agent: "claude"},
	})
	if !rep.HasFailures() {
		t.Fatalf("expected HOME-on-emptyDir to fail; got %+v", rep)
	}
	if !hasFailureMatching(rep, "HOME") {
		t.Errorf("expected failure to mention HOME; got %+v", rep)
	}
}

// TestHomeOnSecretVolumePasses: a Secret-backed HOME mount is assumed to hold
// credentials and is OK.
func TestHomeOnSecretVolumePasses(t *testing.T) {
	srv := newFakeAPIServer()
	srv.secrets["agentloop-credentials"] = "Opaque"
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()
	tmpl := k8s.PodSpec{
		"containers": []any{
			map[string]any{
				"name":  "worker",
				"image": "ghcr.io/guettli/agentloop:latest",
				"env": []any{
					map[string]any{"name": "HOME", "value": "/home/agentloop"},
				},
				"volumeMounts": []any{
					map[string]any{"name": "home", "mountPath": "/home/agentloop"},
				},
			},
		},
		"volumes": []any{
			map[string]any{"name": "home", "secret": map[string]any{"secretName": "agentloop-credentials"}},
		},
	}
	rep := Run(context.Background(), newClient(t, ts.URL), Options{
		Namespace: "agentloop", LoopName: "acme", Template: tmpl,
		Acpx: &agent.Config{Agent: "claude"},
	})
	if rep.HasFailures() {
		var b bytes.Buffer
		rep.Print(&b)
		t.Fatalf("expected no failures for Secret-backed HOME; got:\n%s", b.String())
	}
}

// TestHomeOnEmptyDirWithInitContainerPasses: an init container that mounts the
// same emptyDir is assumed to write the credentials → OK.
func TestHomeOnEmptyDirWithInitContainerPasses(t *testing.T) {
	srv := newFakeAPIServer()
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()
	tmpl := k8s.PodSpec{
		"initContainers": []any{
			map[string]any{
				"name":  "seed-home",
				"image": "ghcr.io/guettli/agentloop:latest",
				"volumeMounts": []any{
					map[string]any{"name": "home", "mountPath": "/home/agentloop"},
				},
			},
		},
		"containers": []any{
			map[string]any{
				"name":  "worker",
				"image": "ghcr.io/guettli/agentloop:latest",
				"env": []any{
					map[string]any{"name": "HOME", "value": "/home/agentloop"},
				},
				"volumeMounts": []any{
					map[string]any{"name": "home", "mountPath": "/home/agentloop"},
				},
			},
		},
		"volumes": []any{
			map[string]any{"name": "home", "emptyDir": map[string]any{}},
		},
	}
	rep := Run(context.Background(), newClient(t, ts.URL), Options{
		Namespace: "agentloop", LoopName: "acme", Template: tmpl,
		Acpx: &agent.Config{Agent: "claude"},
	})
	if rep.HasFailures() {
		var b bytes.Buffer
		rep.Print(&b)
		t.Fatalf("expected no failures with init-container-seeded HOME; got:\n%s", b.String())
	}
}

// TestInjectAgentloopMismatchFails: the inject-agentloop init container
// declares its target dir but the worker container does not mount the same
// volume at the same path.
func TestInjectAgentloopMismatchFails(t *testing.T) {
	srv := newFakeAPIServer()
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()
	tmpl := k8s.PodSpec{
		"initContainers": []any{
			map[string]any{
				"name":  "inject-agentloop",
				"image": "ghcr.io/guettli/agentloop:latest",
				"volumeMounts": []any{
					map[string]any{"name": "agentloop-bin", "mountPath": "/agentloop-bin"},
				},
			},
		},
		"containers": []any{
			map[string]any{
				"name":  "worker",
				"image": "ghcr.io/guettli/agentloop:latest",
				// Note: worker does NOT mount agentloop-bin at /agentloop-bin.
			},
		},
		"volumes": []any{
			map[string]any{"name": "agentloop-bin", "emptyDir": map[string]any{}},
		},
	}
	rep := Run(context.Background(), newClient(t, ts.URL), Options{
		Namespace: "agentloop", LoopName: "acme", Template: tmpl,
		AgentloopBinary: "/agentloop-bin/agentloop",
	})
	if !rep.HasFailures() {
		t.Fatalf("expected fail for inject-agentloop mismatch; got %+v", rep)
	}
	if !hasFailureMatching(rep, "agentloop-bin") {
		t.Errorf("expected failure to mention the unmatched volume name; got %+v", rep)
	}
}

// TestInjectAgentloopMatchPasses: both init container and worker container
// mount the same emptyDir at the parent of --worker-binary.
func TestInjectAgentloopMatchPasses(t *testing.T) {
	srv := newFakeAPIServer()
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()
	tmpl := k8s.PodSpec{
		"initContainers": []any{
			map[string]any{
				"name":  "inject-agentloop",
				"image": "ghcr.io/guettli/agentloop:latest",
				"volumeMounts": []any{
					map[string]any{"name": "agentloop-bin", "mountPath": "/agentloop-bin"},
				},
			},
		},
		"containers": []any{
			map[string]any{
				"name":  "worker",
				"image": "ghcr.io/guettli/agentloop:latest",
				"volumeMounts": []any{
					map[string]any{"name": "agentloop-bin", "mountPath": "/agentloop-bin"},
					map[string]any{"name": "home", "mountPath": "/home/agentloop"},
				},
				"env": []any{
					map[string]any{"name": "HOME", "value": "/home/agentloop"},
				},
			},
		},
		"volumes": []any{
			map[string]any{"name": "agentloop-bin", "emptyDir": map[string]any{}},
			map[string]any{"name": "home", "persistentVolumeClaim": map[string]any{"claimName": "loop-data"}},
		},
	}
	rep := Run(context.Background(), newClient(t, ts.URL), Options{
		Namespace: "agentloop", LoopName: "acme", Template: tmpl,
		AgentloopBinary: "/agentloop-bin/agentloop",
		Acpx:            &agent.Config{Agent: "claude"},
	})
	if rep.HasFailures() {
		var b bytes.Buffer
		rep.Print(&b)
		t.Fatalf("unexpected failures: %s", b.String())
	}
}

// TestNoTemplateIsFail: a nil template (e.g. the operator forgot to populate
// pod-spec.json) is a top-level Fail rather than a panic.
func TestNoTemplateIsFail(t *testing.T) {
	srv := newFakeAPIServer()
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()
	rep := Run(context.Background(), newClient(t, ts.URL), Options{
		Namespace: "agentloop", LoopName: "acme",
	})
	if !rep.HasFailures() {
		t.Fatalf("expected fail for nil template; got %+v", rep)
	}
}

// TestOptionalConfigMapReferenceWarns: an optional reference that doesn't
// resolve is a Warn (not a Fail) because the kubelet treats it as best-effort.
func TestOptionalConfigMapReferenceWarns(t *testing.T) {
	srv := newFakeAPIServer()
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()
	tmpl := k8s.PodSpec{
		"containers": []any{
			map[string]any{
				"name":  "worker",
				"image": "ghcr.io/guettli/agentloop:latest",
				"envFrom": []any{
					map[string]any{"configMapRef": map[string]any{"name": "extras", "optional": true}},
				},
				"env": []any{
					map[string]any{"name": "HOME", "value": "/h"},
				},
				"volumeMounts": []any{
					map[string]any{"name": "h", "mountPath": "/h"},
				},
			},
		},
		"volumes": []any{
			map[string]any{"name": "h", "secret": map[string]any{"secretName": "creds"}},
		},
	}
	srv.secrets["creds"] = "Opaque"
	rep := Run(context.Background(), newClient(t, ts.URL), Options{
		Namespace: "agentloop", LoopName: "acme", Template: tmpl,
		Acpx: &agent.Config{Agent: "claude"},
	})
	if rep.HasFailures() {
		var b bytes.Buffer
		rep.Print(&b)
		t.Fatalf("optional reference must not cause failure; got:\n%s", b.String())
	}
	if !hasWarnMatching(rep, "extras") {
		t.Errorf("expected a Warn about optional missing extras ConfigMap; got %+v", rep)
	}
}

// TestDevcontainerImagesBothChecked: in devcontainer mode the envbuilder image
// and the fallback image both flow through the image-pullability check.
func TestDevcontainerImagesBothChecked(t *testing.T) {
	srv := newFakeAPIServer()
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()
	tmpl := k8s.PodSpec{
		"containers": []any{
			map[string]any{
				"name":  "worker",
				"image": "ghcr.io/guettli/agentloop:latest",
				"env": []any{
					map[string]any{"name": "HOME", "value": "/h"},
				},
				"volumeMounts": []any{
					map[string]any{"name": "h", "mountPath": "/h"},
				},
			},
		},
		"volumes": []any{
			map[string]any{"name": "h", "secret": map[string]any{"secretName": "creds"}},
		},
	}
	srv.secrets["creds"] = "Opaque"
	rep := Run(context.Background(), newClient(t, ts.URL), Options{
		Namespace: "agentloop", LoopName: "acme", Template: tmpl,
		Devcontainer:    true,
		EnvbuilderImage: "ghcr.io/coder/envbuilder:1.3.0",
		WorkerImage:     "ghcr.io/guettli/agentloop:latest",
		Acpx:            &agent.Config{Agent: "claude"},
	})
	// Both images on ghcr.io → no failures, but each image should produce its
	// own check entry so the operator sees them validated separately.
	if rep.HasFailures() {
		var b bytes.Buffer
		rep.Print(&b)
		t.Fatalf("unexpected failures: %s", b.String())
	}
	gotEnvbuilder := false
	gotFallback := false
	for _, c := range rep.Checks {
		if strings.Contains(c.Message, "ghcr.io/coder/envbuilder:1.3.0") {
			gotEnvbuilder = true
		}
		if strings.Contains(c.Name, "envbuilder fallback image") {
			gotFallback = true
		}
	}
	if !gotEnvbuilder {
		t.Errorf("expected an envbuilder image check; got %+v", rep)
	}
	if !gotFallback {
		t.Errorf("expected an envbuilder fallback image check; got %+v", rep)
	}
}

func TestRegistryHost(t *testing.T) {
	cases := []struct {
		ref, want string
	}{
		{"alpine", "docker.io"},
		{"library/alpine", "docker.io"},
		{"ghcr.io/foo/bar:tag", "ghcr.io"},
		{"docker.io/library/alpine", "docker.io"},
		{"localhost:5000/foo", "localhost:5000"},
		{"registry.example.com/foo:1", "registry.example.com"},
	}
	for _, c := range cases {
		if got := registryHost(c.ref); got != c.want {
			t.Errorf("registryHost(%q) = %q, want %q", c.ref, got, c.want)
		}
	}
}

func TestReportPrintGroupsFailuresFirst(t *testing.T) {
	r := Report{Checks: []Check{
		{Name: "ok-check", Loop: "a", Status: StatusOK, Message: "all good"},
		{Name: "fail-check", Loop: "a", Status: StatusFail, Message: "broken"},
		{Name: "warn-check", Loop: "a", Status: StatusWarn, Message: "suspicious"},
	}}
	var b bytes.Buffer
	r.Print(&b)
	out := b.String()
	failIdx := strings.Index(out, "fail-check")
	warnIdx := strings.Index(out, "warn-check")
	okIdx := strings.Index(out, "ok-check")
	if failIdx == -1 || warnIdx == -1 || okIdx == -1 {
		t.Fatalf("output missing one of the checks: %s", out)
	}
	if failIdx >= warnIdx || warnIdx >= okIdx {
		t.Errorf("expected order fail < warn < ok in output; got:\n%s", out)
	}
}

func hasFailureMatching(r Report, substr string) bool {
	for _, c := range r.Checks {
		if c.Status == StatusFail && strings.Contains(c.Message+" "+c.Detail, substr) {
			return true
		}
	}
	return false
}

func hasWarnMatching(r Report, substr string) bool {
	for _, c := range r.Checks {
		if c.Status == StatusWarn && strings.Contains(c.Message+" "+c.Detail, substr) {
			return true
		}
	}
	return false
}
