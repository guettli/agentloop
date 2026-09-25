// This test lives in the external agent_test package on purpose: internal/config
// imports internal/agent (Repo.validate resolves a prompt's `tool:` against the
// acpx-config's tools list), so an in-package test importing internal/config
// would be an import cycle. The external test package may import both.
package agent_test

import (
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
)

// TestDefaultAcpxConfigYAMLPinsModel keeps the seeded config.DefaultAcpxConfigYAML
// in sync with the pinned default: the prefilled config a new repo gets already
// carries the model, so an operator sees it rather than relying on the fallback.
func TestDefaultAcpxConfigYAMLPinsModel(t *testing.T) {
	c, err := agent.ParseConfig([]byte(config.DefaultAcpxConfigYAML))
	if err != nil {
		t.Fatalf("ParseConfig(DefaultAcpxConfigYAML): %v", err)
	}
	if joined := strings.Join(c.GlobalArgs, " "); !strings.Contains(joined, "--model "+agent.DefaultAgentModel) {
		t.Errorf("DefaultAcpxConfigYAML globalArgs = %q, want it to pin %q", joined, agent.DefaultAgentModel)
	}
}
