package main

import (
	"testing"

	forges "github.com/git-pkgs/forge"
)

func issueWithLabels(names ...string) forges.Issue {
	ls := make([]forges.Label, 0, len(names))
	for _, n := range names {
		ls = append(ls, forges.Label{Name: n})
	}
	return forges.Issue{Labels: ls}
}

// isUntriaged is the seed command's inclusion filter: an issue is a candidate
// only when it carries no loop/* label AND no triage parking label, so
// mid-flight, already-decided and backlog-parked issues are never re-seeded
// (which would break the single-loop-label invariant and churn parked issues).
func TestIsUntriaged(t *testing.T) {
	parked := map[string]bool{"later": true}
	cases := []struct {
		name   string
		issue  forges.Issue
		wantOK bool
	}{
		{"no labels", issueWithLabels(), true},
		{"only non-loop labels", issueWithLabels("bug", "enhancement"), true},
		{"already triaged", issueWithLabels("loop/triage"), false},
		{"mid-flight plan", issueWithLabels("loop/plan-in-process"), false},
		{"done", issueWithLabels("bug", "loop/plan-done"), false},
		{"backlog parked", issueWithLabels("later"), false},
		{"backlog parked with other labels", issueWithLabels("bug", "later"), false},
	}
	for _, c := range cases {
		if got := isUntriaged(c.issue, parked); got != c.wantOK {
			t.Errorf("%s: isUntriaged = %v, want %v", c.name, got, c.wantOK)
		}
	}
}

// triageParkingLabels derives the parked-label set from the built-in triage
// prompt's routes, so a renamed backlog target stays in sync without touching
// the seed command.
func TestTriageParkingLabels(t *testing.T) {
	parked, err := triageParkingLabels()
	if err != nil {
		t.Fatal(err)
	}
	if !parked["later"] {
		t.Errorf("triageParkingLabels = %v, want it to contain %q", parked, "later")
	}
	// Sentinels and loop/* targets are transitions, not parking labels.
	for _, notParked := range []string{"close", "loop/plan", "NeedSupervisor"} {
		if parked[notParked] {
			t.Errorf("triageParkingLabels = %v, must NOT contain %q", parked, notParked)
		}
	}
}

// repoURLFromFlag lets the operator pass a bare owner/name (assumed github.com)
// or a full URL, so `--repo guettli/otelhouse` and a pasted clone URL both work.
func TestRepoURLFromFlag(t *testing.T) {
	cases := map[string]string{
		"guettli/otelhouse":                    "https://github.com/guettli/otelhouse",
		" guettli/otelhouse ":                  "https://github.com/guettli/otelhouse",
		"https://github.com/guettli/otelhouse": "https://github.com/guettli/otelhouse",
		"git@github.com:guettli/otelhouse.git": "git@github.com:guettli/otelhouse.git",
	}
	for in, want := range cases {
		if got := repoURLFromFlag(in); got != want {
			t.Errorf("repoURLFromFlag(%q) = %q, want %q", in, got, want)
		}
	}
}

// The seed command and the running loop must agree on which label triggers
// triage; both derive it from the built-in prompt.
func TestTriageInputLabel(t *testing.T) {
	got, err := triageInputLabel()
	if err != nil {
		t.Fatal(err)
	}
	if got != "loop/triage" {
		t.Errorf("triageInputLabel = %q, want loop/triage", got)
	}
}
