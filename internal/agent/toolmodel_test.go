package agent

import (
	"strings"
	"testing"
)

// The --model inheritance trap (issue #1411). A tool that switches to a
// non-Claude agent and names no model of its own must not be handed the base
// config's Anthropic model id — acpx rejects it before the agent does any work
// ("Cannot apply --model …"), which is precisely a reviewing agent that cannot
// start. Both leak routes are covered: the `model:` field, and an explicit
// `--model` in globalArgs the tool inherits because it declares none.
func TestResolveToolDoesNotLeakTheBaseModelToAnotherAgent(t *testing.T) {
	for _, tc := range []struct {
		name string
		yaml string
	}{
		{
			name: "base names the model in the model: field",
			yaml: "agent: claude\nmodel: opus[1m]\nglobalArgs: [--approve-all]\n" +
				"tools:\n  - name: gemini\n    label: ai/gemini\n    agent: gemini\n    globalArgs: [--approve-all]\n",
		},
		{
			name: "base names the model in globalArgs and the tool declares none",
			// The shipped DefaultAcpxConfigYAML shape, plus the review-step tool
			// example from docs/label-state-machine.md with its globalArgs removed.
			yaml: "agent: claude\nglobalArgs: [--approve-all, --model, 'opus[1m]']\n" +
				"tools:\n  - name: gemini\n    label: ai/gemini\n    agent: gemini\n",
		},
		{
			name: "base names the model in promptArgs and the tool declares none",
			yaml: "agent: claude\npromptArgs: [--model, 'opus[1m]']\n" +
				"tools:\n  - name: gemini\n    label: ai/gemini\n    agent: gemini\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := ParseConfig([]byte(tc.yaml))
			if err != nil {
				t.Fatal(err)
			}
			out, err := c.ResolveTool("gemini")
			if err != nil {
				t.Fatal(err)
			}
			if out.Agent != "gemini" {
				t.Fatalf("resolved agent = %q, want gemini", out.Agent)
			}
			all := strings.Join(append(append([]string(nil), out.GlobalArgs...), out.PromptArgs...), " ")
			if strings.Contains(all, "opus") {
				t.Errorf("gemini run was handed the base's Claude model: args = %q, model = %q", all, out.Model)
			}
			if strings.Contains(out.Model, "opus") {
				t.Errorf("resolved Model = %q — pinDefaultModel would append it to GlobalArgs", out.Model)
			}
		})
	}
}

// The flip side: a tool that names its own model keeps it, and a tool that runs
// the SAME agent as the base still inherits the base's model. Dropping either
// would silently downgrade every existing single-agent config to the default.
func TestResolveToolKeepsModelsItShould(t *testing.T) {
	yaml := "agent: claude\nmodel: opus[1m]\nglobalArgs: [--approve-all]\n" +
		"tools:\n" +
		"  - name: gemini-pinned\n    label: ai/gemini\n    agent: gemini\n    model: gemini-2.5-pro\n" +
		"  - name: claude-native\n    label: ai/claude\n"
	c, err := ParseConfig([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := c.ResolveTool("gemini-pinned")
	if err != nil {
		t.Fatal(err)
	}
	if pinned.Model != "gemini-2.5-pro" {
		t.Errorf("tool model = %q, want gemini-2.5-pro", pinned.Model)
	}
	if !hasModelFlag(pinned.GlobalArgs) {
		t.Errorf("the tool's own model was not pinned: %v", pinned.GlobalArgs)
	}
	same, err := c.ResolveTool("claude-native")
	if err != nil {
		t.Fatal(err)
	}
	if same.Model != "opus[1m]" {
		t.Errorf("a same-agent tool lost the base model: %q", same.Model)
	}
}
