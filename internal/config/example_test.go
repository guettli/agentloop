package config

import "testing"

// TestExampleLoopIsValid keeps the committed example/ in sync with the parser.
func TestExampleLoopIsValid(t *testing.T) {
	loop, err := LoadLoop("../../example/loop/agentloop")
	if err != nil {
		t.Fatalf("example loop should be valid: %v", err)
	}
	if len(loop.Prompts) != 3 {
		t.Fatalf("expected 3 example prompts, got %d", len(loop.Prompts))
	}
}
