package agent

import (
	"strings"
	"testing"
)

const toolCfgYAML = "agent: claude\nglobalArgs: [--approve-all, --model, \"opus[1m]\"]\n" +
	"tools:\n  - {name: gemini, label: ai/gemini, agent: gemini, globalArgs: [--approve-all]}\n"

// ResolveTool selects a tool by name, ignoring the issue's labels — the
// per-phase override a label-selected tool cannot express.
func TestResolveToolByName(t *testing.T) {
	c, err := ParseConfig([]byte(toolCfgYAML))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	out, err := c.ResolveTool("gemini")
	if err != nil {
		t.Fatalf("ResolveTool: %v", err)
	}
	if out.Agent != "gemini" {
		t.Errorf("Agent = %q, want %q", out.Agent, "gemini")
	}
	if len(out.Agents) != 1 || out.Agents[0] != "gemini" {
		t.Errorf("fallback Agents not reset to [gemini]: %+v", out.Agents)
	}
	// The base pins an Anthropic model in globalArgs; the tool replaces the
	// slice wholesale, so the Claude-only flag must not leak into the Gemini run.
	for _, a := range out.GlobalArgs {
		if strings.Contains(a, "opus") {
			t.Errorf("base globalArgs leaked into the tool run: %+v", out.GlobalArgs)
		}
	}
	if len(out.Tools) != 0 {
		t.Errorf("resolved config leaked the tool list: %+v", out.Tools)
	}
	if len(c.Tools) != 1 {
		t.Error("ResolveTool must not mutate the receiver")
	}
}

// An unknown name is an error, never a silent fallback to the base agent.
func TestResolveToolUnknownNameErrors(t *testing.T) {
	c, err := ParseConfig([]byte(toolCfgYAML))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if _, err := c.ResolveTool("gemeni"); err == nil {
		t.Fatal("expected an error for an undeclared tool name")
	}
}

func TestResolveToolNilConfig(t *testing.T) {
	var c *Config
	if _, err := c.ResolveTool("gemini"); err == nil {
		t.Fatal("expected an error resolving a tool against a nil config")
	}
}
