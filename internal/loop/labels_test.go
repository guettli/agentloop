package loop

import (
	"testing"

	forges "github.com/git-pkgs/forge"
)

func TestSortByPriorityOldestFirst(t *testing.T) {
	issues := []forges.Issue{
		{Number: 3},
		{Number: 1},
		{Number: 2},
	}
	sortByPriority(issues)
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
	sortByPriority(issues)
	// Urgent issues first (oldest urgent first), then non-urgent (oldest first).
	wantOrder := []int{2, 5, 1, 3}
	for i, want := range wantOrder {
		if issues[i].Number != want {
			t.Fatalf("position %d: got %d, want %d", i, issues[i].Number, want)
		}
	}
}
