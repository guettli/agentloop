package agent

import "testing"

// TestExampleAcpxConfigIsValid keeps the committed example acpx-config valid.
func TestExampleAcpxConfigIsValid(t *testing.T) {
	c, err := LoadConfig("../../example/loops/agentloop/acpx-config")
	if err != nil {
		t.Fatalf("example acpx-config should be valid: %v", err)
	}
	if c.Agent != "claude" {
		t.Fatalf("agent = %q", c.Agent)
	}
}
