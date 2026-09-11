package k8s

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// sarServer fakes the SelfSubjectAccessReview endpoint: it decodes the review,
// looks the requested (verb, resource[/subresource]) up in allow, and echoes
// the object back with .status.allowed set. A key absent from allow is denied.
func sarServer(t *testing.T, allow map[string]bool) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/authorization.k8s.io/v1/selfsubjectaccessreviews", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("SelfSubjectAccessReview must be POSTed, got %s", r.Method)
		}
		var review selfSubjectAccessReview
		if err := json.NewDecoder(r.Body).Decode(&review); err != nil {
			t.Errorf("decode review body: %v", err)
		}
		ra := review.Spec.ResourceAttributes
		key := ra.Verb + " " + ra.Resource
		if ra.Subresource != "" {
			key += "/" + ra.Subresource
		}
		review.Status.Allowed = allow[key]
		_ = json.NewEncoder(w).Encode(review)
	})
	return httptest.NewServer(mux)
}

func TestCanI(t *testing.T) {
	ts := sarServer(t, map[string]bool{"get secrets": true})
	defer ts.Close()
	c := &Client{BaseURL: ts.URL, Token: "t", Namespace: "agentloop", HTTPClient: &http.Client{Timeout: 2 * time.Second}}

	ok, err := c.CanI(context.Background(), "agentloop", "get", "", "secrets", "")
	if err != nil || !ok {
		t.Fatalf("get secrets should be allowed: ok=%v err=%v", ok, err)
	}
	ok, err = c.CanI(context.Background(), "agentloop", "delete", "batch", "jobs", "")
	if err != nil || ok {
		t.Fatalf("delete jobs should be denied: ok=%v err=%v", ok, err)
	}
}

func TestPreflightDispatchRBACAllGranted(t *testing.T) {
	allow := map[string]bool{}
	for _, p := range RequiredDispatchPermissions() {
		allow[p.Verb+" "+p.Resource+subSuffix(p.Subresource)] = true
	}
	ts := sarServer(t, allow)
	defer ts.Close()
	c := &Client{BaseURL: ts.URL, Token: "t", Namespace: "agentloop", HTTPClient: &http.Client{Timeout: 2 * time.Second}}

	denied, err := PreflightDispatchRBAC(context.Background(), c, "agentloop")
	if err != nil {
		t.Fatalf("preflight errored: %v", err)
	}
	if len(denied) != 0 {
		t.Fatalf("all permissions granted, want no denials, got %v", denied)
	}
}

func TestPreflightDispatchRBACReportsMissingSecretGet(t *testing.T) {
	// Reproduce the 2026-09 outage's RBAC half: everything granted except the
	// legacy-secret probe's "get secrets".
	allow := map[string]bool{}
	for _, p := range RequiredDispatchPermissions() {
		allow[p.Verb+" "+p.Resource+subSuffix(p.Subresource)] = true
	}
	delete(allow, "get secrets")
	ts := sarServer(t, allow)
	defer ts.Close()
	c := &Client{BaseURL: ts.URL, Token: "t", Namespace: "agentloop", HTTPClient: &http.Client{Timeout: 2 * time.Second}}

	denied, err := PreflightDispatchRBAC(context.Background(), c, "agentloop")
	if err != nil {
		t.Fatalf("preflight errored: %v", err)
	}
	if len(denied) != 1 || denied[0].Resource != "secrets" || denied[0].Verb != "get" {
		t.Fatalf("want exactly [get secrets] denied, got %v", denied)
	}
	if got := denied[0].String(); got != "get secrets" {
		t.Errorf("permission String() = %q, want %q", got, "get secrets")
	}
}

func subSuffix(sub string) string {
	if sub == "" {
		return ""
	}
	return "/" + sub
}
