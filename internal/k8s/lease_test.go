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

// fakeAPIServer is a minimal stand-in for the K8s API server with just the
// Lease endpoints the leader-election loop touches. It is enough to exercise
// acquire/renew/conflict transitions without depending on a real cluster.
type fakeAPIServer struct {
	mu        sync.Mutex
	lease     *Lease
	rv        int
	conflictN int // how many UpdateLease calls to fail with 409 before succeeding
	calls     map[string]int
}

func newFakeAPIServer() *fakeAPIServer {
	return &fakeAPIServer{calls: map[string]int{}}
}

func (f *fakeAPIServer) handler(t *testing.T) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/coordination.k8s.io/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls[r.Method]++
		switch r.Method {
		case http.MethodGet:
			if f.lease == nil {
				writeAPIError(w, http.StatusNotFound, "NotFound", "lease not found")
				return
			}
			_ = json.NewEncoder(w).Encode(f.lease)
		case http.MethodPost:
			if f.lease != nil {
				writeAPIError(w, http.StatusConflict, "AlreadyExists", "lease already exists")
				return
			}
			var in Lease
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				writeAPIError(w, http.StatusBadRequest, "BadRequest", err.Error())
				return
			}
			f.rv++
			in.Metadata.ResourceVersion = formatRV(f.rv)
			f.lease = &in
			_ = json.NewEncoder(w).Encode(f.lease)
		case http.MethodPut:
			var in Lease
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				writeAPIError(w, http.StatusBadRequest, "BadRequest", err.Error())
				return
			}
			if f.conflictN > 0 {
				f.conflictN--
				writeAPIError(w, http.StatusConflict, "Conflict", "stale resourceVersion")
				return
			}
			if f.lease != nil && in.Metadata.ResourceVersion != f.lease.Metadata.ResourceVersion {
				writeAPIError(w, http.StatusConflict, "Conflict", "stale resourceVersion")
				return
			}
			f.rv++
			in.Metadata.ResourceVersion = formatRV(f.rv)
			f.lease = &in
			_ = json.NewEncoder(w).Encode(f.lease)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
	return mux
}

func writeAPIError(w http.ResponseWriter, code int, reason, msg string) {
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(APIError{Code: code, Reason: reason, Message: msg, Status: "Failure"})
}

func formatRV(n int) string {
	// resourceVersion is opaque to us so any monotonic string works.
	return strings.TrimSpace(time.Now().Format("150405.000000") + "-" + intToString(n))
}

func intToString(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

func newTestClient(t *testing.T, baseURL string) *Client {
	t.Helper()
	return &Client{
		BaseURL:    baseURL,
		Token:      "test-token",
		Namespace:  "agentloop",
		HTTPClient: &http.Client{Timeout: 2 * time.Second},
	}
}

func TestLeaseAcquireOnEmptyNamespace(t *testing.T) {
	srv := newFakeAPIServer()
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()
	client := newTestClient(t, ts.URL)

	cfg := LeaderElectionConfig{
		Namespace:     "agentloop",
		Name:          "agentloop",
		Identity:      "pod-a",
		LeaseDuration: 30 * time.Second,
		RenewDeadline: 10 * time.Second,
		RetryPeriod:   1 * time.Second,
	}
	ok, err := client.tryAcquire(context.Background(), cfg)
	if err != nil || !ok {
		t.Fatalf("first acquire = (%v, %v), want (true, nil)", ok, err)
	}
	srv.mu.Lock()
	got := srv.lease
	srv.mu.Unlock()
	if got == nil || got.Spec.HolderIdentity != "pod-a" {
		t.Fatalf("lease not written or wrong holder: %+v", got)
	}
	if got.Spec.LeaseTransitions != 0 {
		t.Errorf("first lease should have LeaseTransitions=0, got %d", got.Spec.LeaseTransitions)
	}
}

func TestLeaseStealAfterExpiry(t *testing.T) {
	srv := newFakeAPIServer()
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()
	client := newTestClient(t, ts.URL)

	// Pre-seed the server with an expired lease held by pod-a.
	expiredRenew := time.Now().Add(-1 * time.Minute).UTC().Format(time.RFC3339Nano)
	dur := int32(30)
	srv.mu.Lock()
	srv.rv++
	srv.lease = &Lease{
		Metadata: ObjectMeta{Name: "agentloop", Namespace: "agentloop", ResourceVersion: formatRV(srv.rv)},
		Spec: LeaseSpec{
			HolderIdentity:       "pod-a",
			LeaseDurationSeconds: &dur,
			RenewTime:            expiredRenew,
		},
	}
	srv.mu.Unlock()

	cfg := LeaderElectionConfig{
		Namespace: "agentloop", Name: "agentloop", Identity: "pod-b",
		LeaseDuration: 30 * time.Second, RenewDeadline: 10 * time.Second, RetryPeriod: 1 * time.Second,
	}
	ok, err := client.tryAcquire(context.Background(), cfg)
	if err != nil || !ok {
		t.Fatalf("steal acquire = (%v, %v), want (true, nil)", ok, err)
	}
	srv.mu.Lock()
	got := srv.lease
	srv.mu.Unlock()
	if got.Spec.HolderIdentity != "pod-b" {
		t.Fatalf("lease should now be held by pod-b, got %q", got.Spec.HolderIdentity)
	}
	if got.Spec.LeaseTransitions != 1 {
		t.Errorf("transitions should increment to 1 after steal, got %d", got.Spec.LeaseTransitions)
	}
}

func TestLeaseRejectsLiveHolder(t *testing.T) {
	srv := newFakeAPIServer()
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()
	client := newTestClient(t, ts.URL)

	now := time.Now().UTC().Format(time.RFC3339Nano)
	dur := int32(30)
	srv.mu.Lock()
	srv.rv++
	srv.lease = &Lease{
		Metadata: ObjectMeta{Name: "agentloop", Namespace: "agentloop", ResourceVersion: formatRV(srv.rv)},
		Spec:     LeaseSpec{HolderIdentity: "pod-a", LeaseDurationSeconds: &dur, RenewTime: now},
	}
	srv.mu.Unlock()

	cfg := LeaderElectionConfig{
		Namespace: "agentloop", Name: "agentloop", Identity: "pod-b",
		LeaseDuration: 30 * time.Second, RenewDeadline: 10 * time.Second, RetryPeriod: 1 * time.Second,
	}
	ok, err := client.tryAcquire(context.Background(), cfg)
	if err != nil {
		t.Fatalf("tryAcquire returned error: %v", err)
	}
	if ok {
		t.Fatal("tryAcquire should refuse to steal a live lease")
	}
}

func TestLeaseConflictRetried(t *testing.T) {
	srv := newFakeAPIServer()
	srv.conflictN = 1 // first UpdateLease will 409
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()
	client := newTestClient(t, ts.URL)

	// First acquire (create) succeeds.
	cfg := LeaderElectionConfig{
		Namespace: "agentloop", Name: "agentloop", Identity: "pod-a",
		LeaseDuration: 30 * time.Second, RenewDeadline: 10 * time.Second, RetryPeriod: 1 * time.Second,
	}
	if ok, err := client.tryAcquire(context.Background(), cfg); err != nil || !ok {
		t.Fatalf("create acquire = (%v, %v)", ok, err)
	}
	// Force an expired-lease path so tryAcquire issues an UpdateLease (which
	// the server will 409 once).
	dur := int32(30)
	expired := time.Now().Add(-1 * time.Minute).UTC().Format(time.RFC3339Nano)
	srv.mu.Lock()
	srv.lease.Spec.RenewTime = expired
	srv.lease.Spec.LeaseDurationSeconds = &dur
	srv.mu.Unlock()
	ok, err := client.tryAcquire(context.Background(), cfg)
	if err != nil {
		t.Fatalf("tryAcquire after conflict: %v", err)
	}
	if ok {
		t.Fatal("first tryAcquire after conflict should return false (not an error)")
	}
}

func TestLeaderElectionRejectsBadConfig(t *testing.T) {
	client := &Client{HTTPClient: http.DefaultClient}
	err := client.RunLeaderElection(context.Background(), LeaderElectionConfig{
		Identity: "", LeaseDuration: 30 * time.Second, RenewDeadline: 10 * time.Second,
	})
	if err == nil || !strings.Contains(err.Error(), "identity") {
		t.Fatalf("expected identity validation error, got %v", err)
	}
	err = client.RunLeaderElection(context.Background(), LeaderElectionConfig{
		Identity: "x", LeaseDuration: 10 * time.Second, RenewDeadline: 30 * time.Second,
	})
	if err == nil || !strings.Contains(err.Error(), "RenewDeadline") {
		t.Fatalf("expected RenewDeadline validation error, got %v", err)
	}
}

func TestLeaseLiveBoundary(t *testing.T) {
	dur := int32(30)
	now := time.Now()
	l := &Lease{Spec: LeaseSpec{
		HolderIdentity:       "pod-a",
		LeaseDurationSeconds: &dur,
		RenewTime:            now.Add(-29 * time.Second).UTC().Format(time.RFC3339Nano),
	}}
	if !leaseLive(l, now) {
		t.Error("lease renewed 29s ago should be live (duration 30s)")
	}
	l.Spec.RenewTime = now.Add(-31 * time.Second).UTC().Format(time.RFC3339Nano)
	if leaseLive(l, now) {
		t.Error("lease renewed 31s ago should NOT be live (duration 30s)")
	}
	l.Spec.RenewTime = "not-a-time"
	if leaseLive(l, now) {
		t.Error("lease with unparseable RenewTime should NOT be live")
	}
	if leaseLive(&Lease{Spec: LeaseSpec{HolderIdentity: ""}}, now) {
		t.Error("lease with empty HolderIdentity should NOT be live")
	}
}

// silence golint about unused error type — used by future expansion.
var _ = errors.As
