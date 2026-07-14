package forgeapi

import (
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
