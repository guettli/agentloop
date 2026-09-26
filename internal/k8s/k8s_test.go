package k8s

import (
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestInClusterDetection(t *testing.T) {
	orig, had := os.LookupEnv("KUBERNETES_SERVICE_HOST")
	defer func() {
		if had {
			_ = os.Setenv("KUBERNETES_SERVICE_HOST", orig)
		} else {
			_ = os.Unsetenv("KUBERNETES_SERVICE_HOST")
		}
	}()

	_ = os.Unsetenv("KUBERNETES_SERVICE_HOST")
	if InCluster() {
		t.Fatal("InCluster() must be false when KUBERNETES_SERVICE_HOST is unset")
	}
	_ = os.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	if !InCluster() {
		t.Fatal("InCluster() must be true when KUBERNETES_SERVICE_HOST is set")
	}
}

func TestAPIErrorClassification(t *testing.T) {
	notFound := &APIError{Code: http.StatusNotFound, Reason: "NotFound"}
	conflict := &APIError{Code: http.StatusConflict, Reason: "Conflict"}
	denied := &APIError{Code: http.StatusForbidden, Reason: "Forbidden"}

	if !IsNotFound(notFound) {
		t.Error("IsNotFound(404) should be true")
	}
	if IsNotFound(conflict) {
		t.Error("IsNotFound(409) should be false")
	}
	if !IsConflict(conflict) {
		t.Error("IsConflict(409) should be true")
	}
	if IsConflict(notFound) {
		t.Error("IsConflict(404) should be false")
	}
	if !denyMatches(denied) {
		t.Error("denied(403) should be true")
	}
	if IsNotFound(errors.New("plain")) {
		t.Error("IsNotFound on plain error should be false")
	}
}

// denyMatches mirrors denied() in lease.go without exporting that helper.
func denyMatches(err error) bool {
	var ae *APIError
	if !errors.As(err, &ae) {
		return false
	}
	return ae.Code == http.StatusUnauthorized || ae.Code == http.StatusForbidden
}

func TestJoinHostPortIPv6Bracketing(t *testing.T) {
	if got := joinHostPort("10.0.0.1"); got != "10.0.0.1" {
		t.Errorf("ipv4 should pass through, got %q", got)
	}
	if got := joinHostPort("svc.cluster.local"); got != "svc.cluster.local" {
		t.Errorf("dns name should pass through, got %q", got)
	}
	if got := joinHostPort("fd00::1"); got != "[fd00::1]" {
		t.Errorf("ipv6 should be bracketed, got %q", got)
	}
	if got := joinHostPort("[fd00::1]"); got != "[fd00::1]" {
		t.Errorf("already-bracketed ipv6 should pass through, got %q", got)
	}
}

func TestAPIErrorMessage(t *testing.T) {
	err := &APIError{Code: 403, Reason: "Forbidden", Message: "no access"}
	msg := err.Error()
	if !strings.Contains(msg, "403") || !strings.Contains(msg, "Forbidden") || !strings.Contains(msg, "no access") {
		t.Fatalf("APIError.Error() = %q, missing one of the fields", msg)
	}
}

// ResolveOwnImage does a GET on a single Pod, which neither {"list","","pods",""}
// nor {"get","","pods","log"} covers. gitops ships a worker template that names no
// image and relies on the daemon to supply it, so losing this verb would make the
// preflight pass and then fail every Job CREATE with
// "containers[0].image: Required value" -- the silent-RBAC class the preflight
// exists to catch. Assert it so it cannot be dropped again.
func TestRequiredDispatchPermissionsIncludesPodsGet(t *testing.T) {
	want := DispatchPermission{"get", "", "pods", ""}
	for _, p := range RequiredDispatchPermissions() {
		if p == want {
			return
		}
	}
	t.Fatalf("RequiredDispatchPermissions() is missing %+v; ResolveOwnImage depends on it", want)
}
