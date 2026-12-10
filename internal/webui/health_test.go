package webui

import (
	"errors"
	"net/http"
	"net/http/httptest"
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

func TestReadyzFailsWhenPasskeyStoreIsGone(t *testing.T) {
	b := newMemBackend()
	b.pingErr = errors.New("config db unavailable")
	s := &Server{cfg: Config{Store: store.NewWithBackend(b)}}

	rec := httptest.NewRecorder()
	s.handleReadyz(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz = %d with the store dir deleted, want 503 when the store backend fails", rec.Code)
	}
}
