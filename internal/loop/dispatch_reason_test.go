package loop

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
)

func TestClassifyDispatchFailure(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, "none"},
		{
			// The exact wrapped shape a retired -secrets Secret produces.
			"legacy secret",
			fmt.Errorf("prompt code start: issue 718: %w", errors.New("k8s: legacy agentloop-*-secrets Secret is no longer supported; rename it to -env (found: [agentloop-repo-sharedinbox-secrets])")),
			"legacy_secret",
		},
		{
			// The 403 that wedged the fleet before the RBAC fix.
			"rbac forbidden",
			errors.New(`k8s api 403 Forbidden: secrets "agentloop-worker-secrets" is forbidden: User "system:serviceaccount:agentloop:agentloop" cannot get resource "secrets"`),
			"rbac_forbidden",
		},
		{"template", errors.New("scheduler: job template \"x\" has no pod-spec.json key"), "template"},
		{"no podspec", errors.New("k8s: dispatcher has no PodSpec template"), "template"},
		{"unknown", errors.New("some transient thing"), "other"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyDispatchFailure(tc.err); got != tc.want {
				t.Errorf("classifyDispatchFailure(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

func TestReadStartFailureRoundTrip(t *testing.T) {
	dir := t.TempDir()
	// Absent sidecar: not ok, no error.
	if _, ok := readStartFailure(dir); ok {
		t.Fatal("readStartFailure on empty dir should report ok=false")
	}
	// A DispatchFailed sidecar (what startOne writes) must round-trip so
	// finishOne can recognise and preserve it instead of clobbering the cause.
	writeStartFailure(dir, agent.StartFailure{
		Reason:  "DispatchFailed",
		Message: "worker dispatch failed before the Pod was created: legacy agentloop-*-secrets Secret",
	}, "unknown", time.Unix(1700000000, 0))
	got, ok := readStartFailure(dir)
	if !ok {
		t.Fatal("readStartFailure should find the sidecar just written")
	}
	if got.Reason != "DispatchFailed" || !strings.Contains(got.Message, "legacy agentloop-*-secrets") {
		t.Fatalf("round-trip lost the cause: %+v", got)
	}
}
