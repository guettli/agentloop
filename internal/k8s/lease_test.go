package k8s

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// writeAPIError writes a Kubernetes-style APIError body with the given status,
// used by the internal/k8s tests' fake apiservers.
func writeAPIError(w http.ResponseWriter, code int, reason, msg string) {
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(APIError{Code: code, Reason: reason, Message: msg, Status: "Failure"})
}

// newTestClient builds a *Client pointed at a fake apiserver base URL. Shared by
// the internal/k8s tests that exercise the client without a real cluster.
func newTestClient(t *testing.T, baseURL string) *Client {
	t.Helper()
	return &Client{
		BaseURL:    baseURL,
		Token:      "test-token",
		Namespace:  "agentloop",
		HTTPClient: &http.Client{Timeout: 2 * time.Second},
	}
}
