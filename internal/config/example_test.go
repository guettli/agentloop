package config

import "testing"

// TestExampleRepoIsValid keeps the committed example/ in sync with the parser.
func TestExampleRepoIsValid(t *testing.T) {
	repo, err := LoadRepo("../../example/repo/agentloop")
	if err != nil {
		t.Fatalf("example repo should be valid: %v", err)
	}
	if len(repo.Prompts) != 2 {
		t.Fatalf("expected 2 example prompts, got %d", len(repo.Prompts))
	}
}
