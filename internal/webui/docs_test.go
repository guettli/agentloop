package webui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestOpenAPIYAMLIsServedUnauthenticated checks the raw spec is reachable by
// anyone — `/api/v1/openapi.yaml` is part of the public contract and must not
// gate on a cookie or token.
func TestOpenAPIYAMLIsServedUnauthenticated(t *testing.T) {
	s, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/openapi.yaml", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "yaml") {
		t.Errorf("Content-Type=%q, want yaml", ct)
	}
	body := w.Body.String()
	if !strings.Contains(body, "openapi:") || !strings.Contains(body, "/api/v1/dashboard") {
		t.Errorf("body did not look like the openapi.yaml; first 200 chars:\n%s", body[:min(200, len(body))])
	}
	if !strings.Contains(body, "/api/v1/tokens") {
		t.Errorf("body missing the new /api/v1/tokens path")
	}
}

// TestOpenAPIJSONIsServedUnauthenticated mirrors the YAML test but covers the
// JSON conversion path — Swagger UI loads this version.
func TestOpenAPIJSONIsServedUnauthenticated(t *testing.T) {
	s, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/openapi.json", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("Content-Type=%q", ct)
	}
	var doc map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatalf("json: %v — body=%s", err, w.Body.String())
	}
	paths, _ := doc["paths"].(map[string]any)
	if _, ok := paths["/api/v1/tokens"]; !ok {
		t.Errorf("paths missing /api/v1/tokens; got %v", paths)
	}
}

// TestAPIDocsRendersSwaggerUI sanity-checks the docs viewer — it should be a
// tiny HTML stub that loads the JSON spec.
func TestAPIDocsRendersSwaggerUI(t *testing.T) {
	s, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/docs", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("Content-Type=%q", ct)
	}
	body := w.Body.String()
	for _, want := range []string{"<html", "/api/v1/openapi.json", "swagger-ui"} {
		if !strings.Contains(body, want) {
			t.Errorf("docs body missing %q", want)
		}
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
