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
// only when it carries no loop/* label, so mid-flight and already-decided
// issues are never re-seeded (which would break the single-loop-label
// invariant).
func TestIsUntriaged(t *testing.T) {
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
	}
	for _, c := range cases {
		if got := isUntriaged(c.issue); got != c.wantOK {
			t.Errorf("%s: isUntriaged = %v, want %v", c.name, got, c.wantOK)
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
