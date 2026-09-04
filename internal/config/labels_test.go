package config

import "testing"

// prompts covering the default plan/code steps plus a custom step whose output
// label does NOT follow the "plan"/"code" naming the old timeline heuristics
// keyed on, and a renamed code step whose output label drops the "-done"
// suffix entirely — both of which #1180 was about.
func labelTestPrompts() []*Prompt {
	return []*Prompt{
		{
			Name:           "plan",
			InputLabel:     "loop/plan",
			InProcessLabel: "loop/plan-in-process",
			OutputLabel:    "loop/plan-done",
			QuestionsLabel: "loop/plan-questions",
		},
		{
			Name:           "code",
			InputLabel:     "loop/code",
			InProcessLabel: "loop/code-in-process",
			OutputLabel:    "loop/code-done",
			CIGateLabel:    "loop/code-ci-pending",
		},
		{
			Name:           "repo-check",
			InputLabel:     "loop/repo-check",
			InProcessLabel: "loop/repo-check-in-process",
			OutputLabel:    "loop/repo-check-done",
		},
		{
			Name:           "review",
			InputLabel:     "loop/review",
			InProcessLabel: "loop/review-in-process",
			OutputLabel:    "loop/review-finished", // deliberately not "-done"
		},
	}
}

func TestLabelSetsClassification(t *testing.T) {
	s := NewLabelSets(labelTestPrompts())

	cases := []struct {
		label                        string
		agentOwned, terminal, ciGate bool
	}{
		{"loop/plan", true, false, false},
		{"loop/plan-in-process", true, false, false},
		{"loop/plan-done", false, true, false},
		{"loop/plan-questions", false, true, false},
		{"loop/code", true, false, false},
		{"loop/code-done", false, true, false},
		{"loop/code-ci-pending", false, false, true},
		// The custom and renamed steps the old spelling-based heuristics missed.
		{"loop/repo-check", true, false, false},
		{"loop/repo-check-done", false, true, false},
		{"loop/review-finished", false, true, false},
		// Unknown labels are inert in every set.
		{"loop/", false, false, false},
		{"area/infra", false, false, false},
	}
	for _, c := range cases {
		if got := s.IsAgentOwned(c.label); got != c.agentOwned {
			t.Errorf("IsAgentOwned(%q) = %v, want %v", c.label, got, c.agentOwned)
		}
		if got := s.IsTerminal(c.label); got != c.terminal {
			t.Errorf("IsTerminal(%q) = %v, want %v", c.label, got, c.terminal)
		}
		if got := s.IsCIGate(c.label); got != c.ciGate {
			t.Errorf("IsCIGate(%q) = %v, want %v", c.label, got, c.ciGate)
		}
	}
}

// TestLabelSetsChainedLabelIsAgentOwned pins the defensive precedence rule: if
// one label string is both an OutputLabel and an InputLabel, agent-owned wins
// and IsTerminal reports false — the agent, not a human, makes the next move.
//
// Repo.validate() rejects this dual-role shape, so a validated loop never
// produces it; the fixture below would not pass config loading. The rule exists
// only because NewLabelSets is a pure helper that does not assume validation
// ran, and this test documents which way the tie breaks if it ever does.
func TestLabelSetsChainedLabelIsAgentOwned(t *testing.T) {
	s := NewLabelSets([]*Prompt{
		{Name: "a", InputLabel: "loop/a", OutputLabel: "loop/handoff"},
		{Name: "b", InputLabel: "loop/handoff", OutputLabel: "loop/b-done"},
	})
	if !s.IsAgentOwned("loop/handoff") {
		t.Errorf("chained label should be agent-owned")
	}
	if s.IsTerminal("loop/handoff") {
		t.Errorf("chained label is an input for the next prompt, so it must not be terminal")
	}
}

func TestLabelSetsHasHelpersAndAgentOwnedSet(t *testing.T) {
	s := NewLabelSets(labelTestPrompts())

	if !s.HasTerminal(map[string]bool{"loop/code": true, "loop/repo-check-done": true}) {
		t.Errorf("HasTerminal should detect loop/repo-check-done in the active set")
	}
	if s.HasTerminal(map[string]bool{"loop/code": true}) {
		t.Errorf("HasTerminal should be false when no active label is terminal")
	}
	if !s.HasCIGate(map[string]bool{"loop/code-ci-pending": true}) {
		t.Errorf("HasCIGate should detect loop/code-ci-pending in the active set")
	}
	if s.HasCIGate(map[string]bool{"loop/code-done": true}) {
		t.Errorf("HasCIGate should be false when no active label is a CI gate")
	}

	owned := s.AgentOwnedSet()
	for _, want := range []string{
		"loop/plan", "loop/plan-in-process",
		"loop/code", "loop/code-in-process",
		"loop/repo-check", "loop/repo-check-in-process",
		"loop/review", "loop/review-in-process",
	} {
		if !owned[want] {
			t.Errorf("AgentOwnedSet missing %q", want)
		}
	}
	for _, notWant := range []string{"loop/plan-done", "loop/code-ci-pending", "loop/review-finished"} {
		if owned[notWant] {
			t.Errorf("AgentOwnedSet must not contain the non-agent label %q", notWant)
		}
	}
}

// TestNewLabelSetsSkipsEmptyAndNil guards the defensive branches: a nil prompt
// and an unconfigured (empty-string) label slot must not pollute any set.
func TestNewLabelSetsSkipsEmptyAndNil(t *testing.T) {
	s := NewLabelSets([]*Prompt{nil, {Name: "bare"}})
	if s.IsAgentOwned("") || s.IsTerminal("") || s.IsCIGate("") {
		t.Errorf("empty label string must not be a member of any set")
	}
}
