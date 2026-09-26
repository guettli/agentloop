package k8s

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func podJSON(t *testing.T, body string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if want := "/api/v1/namespaces/agentloop/pods/agentloop-abc"; r.URL.Path != want {
			t.Errorf("path = %q, want %q", r.URL.Path, want)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
}

// The daemon container is picked BY NAME, so a sidecar added ahead of it cannot
// silently become the image workers inherit.
func TestResolveOwnImagePrefersDaemonContainerByName(t *testing.T) {
	t.Setenv("POD_NAME", "agentloop-abc")
	ts := podJSON(t, `{"spec":{"containers":[
		{"name":"linkerd-proxy","image":"ghcr.io/linkerd/proxy:1"},
		{"name":"agentloop","image":"ghcr.io/guettli/agentloop:v0.0.568"}]}}`)
	defer ts.Close()

	got, err := ResolveOwnImage(context.Background(), newTestClient(t, ts.URL), "agentloop")
	if err != nil {
		t.Fatalf("ResolveOwnImage: %v", err)
	}
	if got != "ghcr.io/guettli/agentloop:v0.0.568" {
		t.Errorf("image = %q, want the agentloop container's", got)
	}
}

// A renamed daemon container still resolves, via the first container.
func TestResolveOwnImageFallsBackToFirstContainer(t *testing.T) {
	t.Setenv("POD_NAME", "agentloop-abc")
	ts := podJSON(t, `{"spec":{"containers":[{"name":"main","image":"ghcr.io/guettli/agentloop:v9"}]}}`)
	defer ts.Close()

	got, err := ResolveOwnImage(context.Background(), newTestClient(t, ts.URL), "agentloop")
	if err != nil {
		t.Fatalf("ResolveOwnImage: %v", err)
	}
	if got != "ghcr.io/guettli/agentloop:v9" {
		t.Errorf("image = %q, want the first container's", got)
	}
}

// Errors are the caller's cue to fall back to the template, so they must be
// returned rather than papered over with a guess.
func TestResolveOwnImageErrorsWhenNoContainers(t *testing.T) {
	t.Setenv("POD_NAME", "agentloop-abc")
	ts := podJSON(t, `{"spec":{"containers":[]}}`)
	defer ts.Close()

	if _, err := ResolveOwnImage(context.Background(), newTestClient(t, ts.URL), "agentloop"); err == nil {
		t.Fatal("want an error when the Pod reports no containers")
	}
}
