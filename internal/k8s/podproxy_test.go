package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeProxyServer is a stand-in for the K8s API server that exposes just the
// routes FindLeaderPod and PodProxyGet touch: the coordination Lease GET, a
// label-selected pods LIST and the pod-proxy subresource. Wiring these into
// httptest lets us prove the cluster-status command's API path end-to-end
// without spinning up a real cluster.
type fakeProxyServer struct {
	mu       sync.Mutex
	lease    *Lease
	pods     []Pod
	proxied  []string // request paths the proxy received
	proxyOut json.RawMessage
}

func (f *fakeProxyServer) handler(t *testing.T) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/coordination.k8s.io/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.lease == nil {
			writeAPIError(w, http.StatusNotFound, "NotFound", "lease not found")
			return
		}
		_ = json.NewEncoder(w).Encode(f.lease)
	})
	mux.HandleFunc("/api/v1/namespaces/agentloop/pods", func(w http.ResponseWriter, r *http.Request) {
		// The proxy subresource paths look like /api/v1/namespaces/.../pods/<pod>:port/proxy/...
		// so this catch-all needs to delegate them; ServeMux gives the more-
		// specific pattern below precedence, but if a future API-server quirk
		// routes through here, fall through to the proxy handler.
		if strings.Contains(r.URL.Path, "/proxy") {
			f.proxyHandler(w, r)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(podList{Items: f.pods})
	})
	mux.HandleFunc("/api/v1/namespaces/agentloop/pods/", func(w http.ResponseWriter, r *http.Request) {
		// Pod-proxy subresource — anything carrying "/proxy" in the path.
		if !strings.Contains(r.URL.Path, "/proxy") {
			writeAPIError(w, http.StatusNotFound, "NotFound", r.URL.Path)
			return
		}
		f.proxyHandler(w, r)
	})
	return mux
}

func (f *fakeProxyServer) proxyHandler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.proxied = append(f.proxied, r.URL.Path)
	w.Header().Set("Content-Type", "application/json")
	if f.proxyOut == nil {
		_, _ = w.Write([]byte("{}"))
		return
	}
	_, _ = w.Write(f.proxyOut)
}

// TestFindLeaderPodPrefersLease covers the primary path: when a coordination
// Lease names a holder, that's the leader regardless of any label-selected
// Pods. This is the only correct answer in HA mode where the leader and the
// standby both match the app=agentloop selector.
func TestFindLeaderPodPrefersLease(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	dur := int32(30)
	f := &fakeProxyServer{
		lease: &Lease{
			Metadata: ObjectMeta{Name: "agentloop", Namespace: "agentloop"},
			Spec: LeaseSpec{
				HolderIdentity:       "agentloop-leader",
				LeaseDurationSeconds: &dur,
				RenewTime:            now,
			},
		},
		// Two pods match the selector; the standby comes alphabetically first
		// so the selector path would return it. The lease must win.
		pods: []Pod{
			{Metadata: ObjectMeta{Name: "agentloop-aaaa", Namespace: "agentloop"}, Status: PodStatus{Phase: "Running"}},
			{Metadata: ObjectMeta{Name: "agentloop-leader", Namespace: "agentloop"}, Status: PodStatus{Phase: "Running"}},
		},
	}
	ts := httptest.NewServer(f.handler(t))
	defer ts.Close()
	c := newTestClient(t, ts.URL)

	ref, err := c.FindLeaderPod(context.Background(), "agentloop", "agentloop", "app=agentloop")
	if err != nil {
		t.Fatalf("FindLeaderPod: %v", err)
	}
	if ref.Pod != "agentloop-leader" {
		t.Errorf("ref.Pod = %q, want agentloop-leader (from Lease)", ref.Pod)
	}
	if ref.Source != "lease" {
		t.Errorf("ref.Source = %q, want lease", ref.Source)
	}
}

// TestFindLeaderPodFallsBackToSelector covers the single-replica path: the
// `daemon` subcommand does not campaign for the Lease, so a NotFound on the
// Lease must not be an error — the selector fallback should return the only
// matching Pod.
func TestFindLeaderPodFallsBackToSelector(t *testing.T) {
	f := &fakeProxyServer{
		pods: []Pod{
			{Metadata: ObjectMeta{Name: "agentloop-only", Namespace: "agentloop"}, Status: PodStatus{Phase: "Running"}},
		},
	}
	ts := httptest.NewServer(f.handler(t))
	defer ts.Close()
	c := newTestClient(t, ts.URL)

	ref, err := c.FindLeaderPod(context.Background(), "agentloop", "agentloop", "app=agentloop")
	if err != nil {
		t.Fatalf("FindLeaderPod: %v", err)
	}
	if ref.Pod != "agentloop-only" {
		t.Errorf("ref.Pod = %q, want agentloop-only", ref.Pod)
	}
	if ref.Source != "selector" {
		t.Errorf("ref.Source = %q, want selector", ref.Source)
	}
}

// TestFindLeaderPodPrefersRunningOverPending picks a Running pod over a
// Pending one even when alphabetically later. An operator running
// cluster-status during a rolling restart shouldn't get pointed at the Pod
// that hasn't come up yet.
func TestFindLeaderPodPrefersRunningOverPending(t *testing.T) {
	f := &fakeProxyServer{
		pods: []Pod{
			{Metadata: ObjectMeta{Name: "agentloop-aaa", Namespace: "agentloop"}, Status: PodStatus{Phase: "Pending"}},
			{Metadata: ObjectMeta{Name: "agentloop-zzz", Namespace: "agentloop"}, Status: PodStatus{Phase: "Running"}},
		},
	}
	ts := httptest.NewServer(f.handler(t))
	defer ts.Close()
	c := newTestClient(t, ts.URL)

	ref, err := c.FindLeaderPod(context.Background(), "agentloop", "agentloop", "app=agentloop")
	if err != nil {
		t.Fatalf("FindLeaderPod: %v", err)
	}
	if ref.Pod != "agentloop-zzz" {
		t.Errorf("ref.Pod = %q, want agentloop-zzz (Running beats Pending)", ref.Pod)
	}
}

// TestFindLeaderPodNoCandidates returns ErrNoLeader when both the Lease and
// the selector come up empty.
func TestFindLeaderPodNoCandidates(t *testing.T) {
	f := &fakeProxyServer{}
	ts := httptest.NewServer(f.handler(t))
	defer ts.Close()
	c := newTestClient(t, ts.URL)

	_, err := c.FindLeaderPod(context.Background(), "agentloop", "agentloop", "app=agentloop")
	if !errors.Is(err, ErrNoLeader) {
		t.Fatalf("err = %v, want ErrNoLeader", err)
	}
}

// TestPodProxyGetBuildsExpectedPath verifies the URL the helper sends to the
// API server: this is the *whole* point of going through pod-proxy rather
// than exec/port-forward, so a regression here would be silent and bad.
func TestPodProxyGetBuildsExpectedPath(t *testing.T) {
	f := &fakeProxyServer{proxyOut: json.RawMessage(`{"hello":"world"}`)}
	ts := httptest.NewServer(f.handler(t))
	defer ts.Close()
	c := newTestClient(t, ts.URL)

	var got map[string]string
	err := c.PodProxyGet(context.Background(),
		LeaderRef{Namespace: "agentloop", Pod: "agentloop-leader"}, 8080,
		"/api/v1/summary", &got)
	if err != nil {
		t.Fatalf("PodProxyGet: %v", err)
	}
	if got["hello"] != "world" {
		t.Errorf("decoded body = %v, want hello=world", got)
	}
	f.mu.Lock()
	paths := append([]string(nil), f.proxied...)
	f.mu.Unlock()
	if len(paths) != 1 {
		t.Fatalf("proxied paths = %v, want 1 call", paths)
	}
	want := "/api/v1/namespaces/agentloop/pods/agentloop-leader:8080/proxy/api/v1/summary"
	if paths[0] != want {
		t.Errorf("proxied path = %q\nwant                %q", paths[0], want)
	}
}

// TestPodProxyGetAddsLeadingSlash covers the path-normalising convenience:
// PodProxyGet can be called with or without a leading "/" and both must
// produce the same proxy URL.
func TestPodProxyGetAddsLeadingSlash(t *testing.T) {
	f := &fakeProxyServer{proxyOut: json.RawMessage(`{}`)}
	ts := httptest.NewServer(f.handler(t))
	defer ts.Close()
	c := newTestClient(t, ts.URL)

	if err := c.PodProxyGet(context.Background(),
		LeaderRef{Namespace: "agentloop", Pod: "p"}, 8080,
		"api/v1/summary", nil); err != nil {
		t.Fatalf("PodProxyGet: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.proxied) != 1 || !strings.HasSuffix(f.proxied[0], "/proxy/api/v1/summary") {
		t.Errorf("proxied paths = %v, want /proxy/api/v1/summary suffix", f.proxied)
	}
}

// TestPodProxyGetEmptyPodErrors guards against a misuse where the caller
// hasn't resolved a LeaderRef.Pod yet.
func TestPodProxyGetEmptyPodErrors(t *testing.T) {
	c := &Client{}
	err := c.PodProxyGet(context.Background(), LeaderRef{Namespace: "agentloop"}, 8080, "/x", nil)
	if err == nil || !strings.Contains(err.Error(), "leader pod is empty") {
		t.Fatalf("err = %v, want 'leader pod is empty'", err)
	}
}
