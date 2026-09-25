package loop

import (
	"context"
	"testing"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/agent"
)

// TestAcpxForRoutesByLabel checks that acpxFor applies an AI tool's overrides
// when the issue carries the tool's label and returns the base config
// otherwise.
func TestAcpxForRoutesByLabel(t *testing.T) {
	base, err := agent.ParseConfig([]byte(
		"agent: claude\ntools:\n  - {name: or, label: ai/openrouter, agent: codex}\n"))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	r := &Runner{Acpx: base}

	plain := r.acpxFor(context.Background(), nil, forges.Issue{Number: 1})
	if plain.Agent != "claude" {
		t.Errorf("unlabelled issue: agent = %q, want claude", plain.Agent)
	}

	routed := r.acpxFor(context.Background(), nil, forges.Issue{
		Number: 2,
		Labels: []forges.Label{{Name: "ai/openrouter"}},
	})
	if routed.Agent != "codex" {
		t.Errorf("labelled issue: agent = %q, want codex", routed.Agent)
	}
	if len(routed.Tools) != 0 {
		t.Errorf("resolved config must not carry tools: %+v", routed.Tools)
	}
}

func TestSortByPriorityOldestFirst(t *testing.T) {
	issues := []forges.Issue{
		{Number: 3},
		{Number: 1},
		{Number: 2},
	}
	sortByPriority(issues, nil)
	for i, want := range []int{1, 2, 3} {
		if issues[i].Number != want {
			t.Fatalf("position %d: got %d, want %d", i, issues[i].Number, want)
		}
	}
}

func TestSortByPriorityUrgentFirst(t *testing.T) {
	urgent := forges.Label{Name: UrgentLabel}
	issues := []forges.Issue{
		{Number: 1},
		{Number: 5, Labels: []forges.Label{urgent}},
		{Number: 3},
		{Number: 2, Labels: []forges.Label{urgent}},
	}
	sortByPriority(issues, nil)
	// Urgent issues first (oldest urgent first), then non-urgent (oldest first).
	wantOrder := []int{2, 5, 1, 3}
	for i, want := range wantOrder {
		if issues[i].Number != want {
			t.Fatalf("position %d: got %d, want %d", i, issues[i].Number, want)
		}
	}
}

func TestSortByPriorityHintedFirst(t *testing.T) {
	urgent := forges.Label{Name: UrgentLabel}
	issues := []forges.Issue{
		{Number: 1},
		{Number: 4, Labels: []forges.Label{urgent}},
		{Number: 3}, // hinted
		{Number: 2},
	}
	// Issue 3 was just touched in the UI; it joins the priority tier alongside
	// the urgent issue 4 and they sort oldest-first ahead of the rest.
	sortByPriority(issues, map[int]bool{3: true})
	wantOrder := []int{3, 4, 1, 2}
	for i, want := range wantOrder {
		if issues[i].Number != want {
			t.Fatalf("position %d: got %d, want %d (order=%v)", i, issues[i].Number, want, numbers(issues))
		}
	}
}

func TestPrioritised(t *testing.T) {
	urgent := forges.Issue{Number: 1, Labels: []forges.Label{{Name: UrgentLabel}}}
	plain := forges.Issue{Number: 2}
	if !prioritised(urgent, nil) {
		t.Error("urgent issue should be prioritised even with no hints")
	}
	if prioritised(plain, nil) {
		t.Error("plain issue should not be prioritised without a hint")
	}
	if !prioritised(plain, map[int]bool{2: true}) {
		t.Error("hinted issue should be prioritised")
	}
}

func numbers(issues []forges.Issue) []int {
	out := make([]int, len(issues))
	for i, is := range issues {
		out[i] = is.Number
	}
	return out
}
