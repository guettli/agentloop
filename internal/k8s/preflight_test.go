package k8s

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRegistryHostOf(t *testing.T) {
	cases := []struct {
		image, want string
	}{
		{"alpine", "docker.io"},
		{"alpine:3.18", "docker.io"},
		{"library/alpine", "docker.io"},
		{"library/alpine:3.18", "docker.io"},
		{"docker.io/library/alpine", "docker.io"},
		{"ghcr.io/guettli/agentloop:latest", "ghcr.io"},
		{"ghcr.io/guettli/sharedinbox-dev:latest", "ghcr.io"},
		{"quay.io/coreos/etcd:v3.5.0", "quay.io"},
		{"localhost:5000/private:latest", "localhost:5000"},
		{"ghcr.io/owner/repo@sha256:abc", "ghcr.io"},
	}
	for _, c := range cases {
		if got := registryHostOf(c.image); got != c.want {
			t.Errorf("registryHostOf(%q) = %q, want %q", c.image, got, c.want)
		}
	}
}

func TestRegistryHostMatchesAuthKeyShapes(t *testing.T) {
	// dockerconfigjson auth keys come in many shapes; the host comparison must
	// see through all of them.
	cases := []struct {
		key, host string
		want      bool
	}{
		{"ghcr.io", "ghcr.io", true},
		{"https://ghcr.io", "ghcr.io", true},
		{"https://ghcr.io/v2/", "ghcr.io", true},
		{"http://ghcr.io", "ghcr.io", true},
		{"quay.io", "ghcr.io", false},
		// docker.io aliases — when the secret says "https://index.docker.io/v1/"
		// and the image is on docker.io, we still consider them the same host.
		{"https://index.docker.io/v1/", "docker.io", true},
		{"registry-1.docker.io", "docker.io", true},
	}
	for _, c := range cases {
		if got := registryHostMatches(c.key, c.host); got != c.want {
			t.Errorf("registryHostMatches(%q, %q) = %v, want %v", c.key, c.host, got, c.want)
		}
	}
}

// pullSecretEndpoints wires the API-server routes the preflight check needs
// (ServiceAccount and Secret reads) onto an httptest mux. saSecrets is the
// list of imagePullSecret names attached to the SA; secrets keys are Secret
// names with their fake dockerconfigjson auths.
func pullSecretEndpoints(t *testing.T, saSecrets []string, secrets map[string]map[string]string) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/namespaces/agentloop/serviceaccounts/", func(w http.ResponseWriter, r *http.Request) {
		var refs []localObjectReference
		for _, n := range saSecrets {
			refs = append(refs, localObjectReference{Name: n})
		}
		_ = json.NewEncoder(w).Encode(serviceAccount{
			Metadata:         ObjectMeta{Name: "agentloop", Namespace: "agentloop"},
			ImagePullSecrets: refs,
		})
	})
	mux.HandleFunc("/api/v1/namespaces/agentloop/secrets/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/agentloop/secrets/")
		auths, ok := secrets[name]
		if !ok {
			writeAPIError(w, http.StatusNotFound, "NotFound", "secret "+name+" not found")
			return
		}
		payload := map[string]any{"auths": map[string]any{}}
		for host, encoded := range auths {
			payload["auths"].(map[string]any)[host] = map[string]any{"auth": encoded}
		}
		body, _ := json.Marshal(payload)
		_ = json.NewEncoder(w).Encode(secret{
			Metadata: ObjectMeta{Name: name, Namespace: "agentloop"},
			Type:     "kubernetes.io/dockerconfigjson",
			Data: map[string]string{
				".dockerconfigjson": base64.StdEncoding.EncodeToString(body),
			},
		})
	})
	return mux
}

func TestCheckWorkerImagePullSecretPublicImage(t *testing.T) {
	// docker.io images must pass without any API call at all.
	c := &Client{} // no HTTPClient — any call would panic.
	spec := PodSpec{
		"serviceAccountName": "agentloop",
		"containers":         []any{map[string]any{"name": "worker", "image": "alpine:3.18"}},
	}
	if err := CheckWorkerImagePullSecret(context.Background(), c, "agentloop", spec); err != nil {
		t.Fatalf("public image must pass: %v", err)
	}
}

func TestCheckWorkerImagePullSecretFromPodSpec(t *testing.T) {
	ts := httptest.NewServer(pullSecretEndpoints(t,
		nil, // no SA-level secrets
		map[string]map[string]string{"ghcr-pull": {"ghcr.io": "user:token"}},
	))
	defer ts.Close()
	c := newTestClient(t, ts.URL)
	spec := PodSpec{
		"serviceAccountName": "agentloop",
		"imagePullSecrets":   []any{map[string]any{"name": "ghcr-pull"}},
		"containers":         []any{map[string]any{"name": "worker", "image": "ghcr.io/guettli/sharedinbox-dev:latest"}},
	}
	if err := CheckWorkerImagePullSecret(context.Background(), c, "agentloop", spec); err != nil {
		t.Fatalf("matching PodSpec pull secret should pass: %v", err)
	}
}

func TestCheckWorkerImagePullSecretFromServiceAccount(t *testing.T) {
	ts := httptest.NewServer(pullSecretEndpoints(t,
		[]string{"ghcr-pull"},
		map[string]map[string]string{"ghcr-pull": {"ghcr.io": "user:token"}},
	))
	defer ts.Close()
	c := newTestClient(t, ts.URL)
	spec := PodSpec{
		"serviceAccountName": "agentloop",
		"containers":         []any{map[string]any{"name": "worker", "image": "ghcr.io/guettli/sharedinbox-dev:latest"}},
	}
	if err := CheckWorkerImagePullSecret(context.Background(), c, "agentloop", spec); err != nil {
		t.Fatalf("matching SA pull secret should pass: %v", err)
	}
}

func TestCheckWorkerImagePullSecretMissing(t *testing.T) {
	// SA exists but has no pull secrets, PodSpec has none either — the exact
	// situation reported in issue #219.
	ts := httptest.NewServer(pullSecretEndpoints(t, nil, nil))
	defer ts.Close()
	c := newTestClient(t, ts.URL)
	spec := PodSpec{
		"serviceAccountName": "agentloop",
		"containers":         []any{map[string]any{"name": "worker", "image": "ghcr.io/guettli/sharedinbox-dev:latest"}},
	}
	err := CheckWorkerImagePullSecret(context.Background(), c, "agentloop", spec)
	if !errors.Is(err, ErrMissingPullSecret) {
		t.Fatalf("err = %v, want ErrMissingPullSecret", err)
	}
	if !strings.Contains(err.Error(), "ghcr.io") {
		t.Errorf("error should mention the registry host, got %v", err)
	}
}

func TestCheckWorkerImagePullSecretHostMismatch(t *testing.T) {
	ts := httptest.NewServer(pullSecretEndpoints(t,
		nil,
		map[string]map[string]string{"only-quay": {"quay.io": "u:t"}},
	))
	defer ts.Close()
	c := newTestClient(t, ts.URL)
	spec := PodSpec{
		"serviceAccountName": "agentloop",
		"imagePullSecrets":   []any{map[string]any{"name": "only-quay"}},
		"containers":         []any{map[string]any{"name": "worker", "image": "ghcr.io/guettli/sharedinbox-dev:latest"}},
	}
	err := CheckWorkerImagePullSecret(context.Background(), c, "agentloop", spec)
	if !errors.Is(err, ErrPullSecretHostMismatch) {
		t.Fatalf("err = %v, want ErrPullSecretHostMismatch", err)
	}
}

func TestCheckWorkerImagePullSecretSecretMissing(t *testing.T) {
	ts := httptest.NewServer(pullSecretEndpoints(t,
		nil,
		nil, // any secret read 404s
	))
	defer ts.Close()
	c := newTestClient(t, ts.URL)
	spec := PodSpec{
		"serviceAccountName": "agentloop",
		"imagePullSecrets":   []any{map[string]any{"name": "ghcr-pull"}},
		"containers":         []any{map[string]any{"name": "worker", "image": "ghcr.io/guettli/sharedinbox-dev:latest"}},
	}
	err := CheckWorkerImagePullSecret(context.Background(), c, "agentloop", spec)
	if !errors.Is(err, ErrUnreadablePullSecret) {
		t.Fatalf("err = %v, want ErrUnreadablePullSecret", err)
	}
}

func TestCheckWorkerImagePullSecretMultipleSecretsPicksMatch(t *testing.T) {
	// Two pull secrets configured (one Quay, one ghcr.io). The check should
	// pass because at least one of them covers the image's registry host.
	ts := httptest.NewServer(pullSecretEndpoints(t,
		nil,
		map[string]map[string]string{
			"quay-pull": {"quay.io": "u:t"},
			"ghcr-pull": {"ghcr.io": "u:t"},
		},
	))
	defer ts.Close()
	c := newTestClient(t, ts.URL)
	spec := PodSpec{
		"serviceAccountName": "agentloop",
		"imagePullSecrets": []any{
			map[string]any{"name": "quay-pull"},
			map[string]any{"name": "ghcr-pull"},
		},
		"containers": []any{map[string]any{"name": "worker", "image": "ghcr.io/guettli/sharedinbox-dev:latest"}},
	}
	if err := CheckWorkerImagePullSecret(context.Background(), c, "agentloop", spec); err != nil {
		t.Fatalf("ghcr-pull should satisfy the check: %v", err)
	}
}

func TestCheckWorkerImagePullSecretMissingSADoesNotError(t *testing.T) {
	// The PodSpec has its own pull secret, and the SA is missing entirely.
	// That should still pass — a missing SA means "nothing to inherit", not
	// "hard failure".
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/namespaces/agentloop/serviceaccounts/", func(w http.ResponseWriter, r *http.Request) {
		writeAPIError(w, http.StatusNotFound, "NotFound", "sa missing")
	})
	mux.HandleFunc("/api/v1/namespaces/agentloop/secrets/", func(w http.ResponseWriter, r *http.Request) {
		body, _ := json.Marshal(map[string]any{"auths": map[string]any{"ghcr.io": map[string]any{"auth": "u:t"}}})
		_ = json.NewEncoder(w).Encode(secret{
			Metadata: ObjectMeta{Name: "ghcr-pull"},
			Type:     "kubernetes.io/dockerconfigjson",
			Data:     map[string]string{".dockerconfigjson": base64.StdEncoding.EncodeToString(body)},
		})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()
	c := newTestClient(t, ts.URL)
	spec := PodSpec{
		"serviceAccountName": "agentloop",
		"imagePullSecrets":   []any{map[string]any{"name": "ghcr-pull"}},
		"containers":         []any{map[string]any{"name": "worker", "image": "ghcr.io/x/y:tag"}},
	}
	if err := CheckWorkerImagePullSecret(context.Background(), c, "agentloop", spec); err != nil {
		t.Fatalf("missing SA + PodSpec secret should pass: %v", err)
	}
}
