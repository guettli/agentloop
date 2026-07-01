package forgeapi

import (
	"context"
	"net/http"
	"testing"
)

func TestShortOp(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"github.com/guettli/agentloop/internal/tracker.(*Client).ListOpenPRs", "tracker.ListOpenPRs"},
		{"github.com/guettli/agentloop/internal/tracker.(*CachedClient).FindPRByBranchPrefix", "tracker.FindPRByBranchPrefix"},
		{"github.com/guettli/agentloop/internal/loop.reconcileCodePRs", "loop.reconcileCodePRs"},
		{"github.com/guettli/agentloop/internal/tracker.(*Client).ListIssuesByLabelConditional", "tracker.ListIssuesByLabelConditional"},
	}
	for _, tc := range cases {
		if got := shortOp(tc.in); got != tc.want {
			t.Errorf("shortOp(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestTransportOpContextOverride verifies WithOp takes precedence over the
// stack-based auto-detection.
func TestTransportOpContextOverride(t *testing.T) {
	obs := &recordObserver{}
	tr := &Transport{
		Next:     &stubRT{resp: &http.Response{StatusCode: 200, Header: http.Header{}, Body: http.NoBody}},
		Observer: obs,
	}
	ctx := WithOp(context.Background(), "custom.op")
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/foo/bar/issues", nil)
	if _, err := tr.RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	if len(obs.calls) != 1 || obs.calls[0].Op != "custom.op" {
		t.Fatalf("WithOp must override auto-detection; got %+v", obs.calls)
	}
}
