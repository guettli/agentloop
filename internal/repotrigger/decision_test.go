package repotrigger

import "testing"

func TestDecide(t *testing.T) {
	const trig, appr = "trigABC", "apprXYZ"
	cases := []struct {
		name  string
		state State
		want  Outcome
	}{
		{"already processed", State{LastDedupKey: trig, ApprovedHash: appr}, Skip},
		{"unpinned new content", State{LastDedupKey: "", ApprovedHash: ""}, PendingApproval},
		{"pinned to old hash", State{LastDedupKey: "", ApprovedHash: "stale"}, PendingApproval},
		{"pinned and changed", State{LastDedupKey: "old", ApprovedHash: appr}, Dispatch},
		{"dedup beats approval", State{LastDedupKey: trig, ApprovedHash: "stale"}, Skip},
	}
	for _, c := range cases {
		if got := Decide(trig, appr, c.state); got != c.want {
			t.Errorf("%s: Decide=%v want %v", c.name, got, c.want)
		}
	}
}
