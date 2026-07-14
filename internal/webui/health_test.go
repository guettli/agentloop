package webui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/guettli/agentloop/internal/webui/store"
)

func TestLivezIsAlwaysOK(t *testing.T) {
	// A Server with no ConfigDB and no Store stands in for "every dependency
	// is down". Liveness must still pass, or Kubernetes would restart the
	// daemon over an outage it cannot fix by restarting.
	s := &Server{mux: http.NewServeMux()}

	rec := httptest.NewRecorder()
	s.handleLivez(rec, httptest.NewRequest(http.MethodGet, "/livez", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("livez = %d, want 200 with every dependency absent", rec.Code)
	}
}

// The CI viewer's ClickHouse backing must not gate readiness: with it down the
// daemon still takes webhooks, runs ticks and dispatches agents. Failing here
// would pull the webhook receiver out of the Service over a broken trace page.
func TestReadyzIgnoresOTelStore(t *testing.T) {
	dir := t.TempDir()
	s := &Server{cfg: Config{Store: store.New(dir), OTelStore: nil}}

	rec := httptest.NewRecorder()
	s.handleReadyz(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("readyz = %d with no OTelStore, want 200 (body: %s)", rec.Code, rec.Body)
	}
}

func TestReadyzFailsWhenPasskeyStoreIsGone(t *testing.T) {
	dir := t.TempDir()
	st := store.New(dir)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("remove store dir: %v", err)
	}

	s := &Server{cfg: Config{Store: st}}

	rec := httptest.NewRecorder()
	s.handleReadyz(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz = %d with the store dir deleted, want 503", rec.Code)
	}
}
