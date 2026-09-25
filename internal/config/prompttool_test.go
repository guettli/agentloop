package config

import (
	"strings"
	"testing"
)

// toolRepo builds a minimal two-prompt Repo whose acpx-config declares the
// named tools, so the per-prompt `tool:` validation can be exercised without
// touching the on-disk loader.
func toolRepo(t *testing.T, acpxYAML string, prompts ...*Prompt) *Repo {
	t.Helper()
	return &Repo{
		Name:           "agentloop",
		Config:         &Config{RepoURL: "https://github.com/guettli/agentloop", Usernames: []string{"guettli"}},
		Prompts:        prompts,
		AcpxConfigYAML: acpxYAML,
	}
}

func toolPrompt(name, base, tool string) *Prompt {
	return &Prompt{
		Name:           name,
		InputLabel:     base,
		InProcessLabel: base + InProcessSuffix,
		OutputLabel:    base + DoneSuffix,
		Tool:           tool,
	}
}

const toolsYAML = "agent: claude\ntools:\n  - {name: gemini, label: ai/gemini, agent: gemini}\n"

func TestPromptToolParsed(t *testing.T) {
	p, err := parsePrompt("review", "<test>/review.md", []byte(
		"---\ninputLabel: loop/review\ninProcessLabel: loop/review-in-process\n"+
			"outputLabel: loop/review-done\ntool: gemini\n---\nreview it\n"))
	if err != nil {
		t.Fatalf("parsePrompt: %v", err)
	}
	if p.Tool != "gemini" {
		t.Errorf("Tool = %q, want %q", p.Tool, "gemini")
	}
}

func TestPromptToolDefaultsEmpty(t *testing.T) {
	p, err := parsePrompt("code", "<test>/code.md", []byte(
		"---\ninputLabel: loop/code\ninProcessLabel: loop/code-in-process\n"+
			"outputLabel: loop/code-done\n---\ncode it\n"))
	if err != nil {
		t.Fatalf("parsePrompt: %v", err)
	}
	if p.Tool != "" {
		t.Errorf("Tool = %q, want empty (no tool: declared)", p.Tool)
	}
}

func TestRepoValidateAcceptsDeclaredTool(t *testing.T) {
	r := toolRepo(t, toolsYAML, toolPrompt("code", "loop/code", ""), toolPrompt("review", "loop/review", "gemini"))
	if err := r.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestRepoValidateRejectsUnknownTool(t *testing.T) {
	r := toolRepo(t, toolsYAML, toolPrompt("review", "loop/review", "gemeni"))
	err := r.Validate()
	if err == nil {
		t.Fatal("expected an error for a tool name the acpx-config does not declare")
	}
	if !strings.Contains(err.Error(), "gemeni") || !strings.Contains(err.Error(), "gemini") {
		t.Fatalf("error should name both the bad tool and the known ones, got: %v", err)
	}
}

// A repo whose acpx-config is empty is legal (the tick engine rejects it
// later, see Repo.AcpxConfigYAML) — validation must not turn that into a
// config-load failure for repos that never asked for a per-prompt tool.
func TestRepoValidateSkipsAcpxParseWithoutTool(t *testing.T) {
	r := toolRepo(t, "", toolPrompt("code", "loop/code", ""))
	if err := r.Validate(); err != nil {
		t.Fatalf("Validate with no tool: and an empty acpx-config: %v", err)
	}
}

func TestRepoValidateRejectsToolWithUnparseableAcpxConfig(t *testing.T) {
	r := toolRepo(t, "", toolPrompt("review", "loop/review", "gemini"))
	if err := r.Validate(); err == nil {
		t.Fatal("expected an error: tool: was requested but the acpx-config cannot be parsed")
	}
}

// A user prompt that overrides a built-in via `default:` keeps its own
// tool: — the built-in's value is only a fallback (applyDefault).
func TestPromptToolSurvivesDefaultDirective(t *testing.T) {
	p, err := parsePrompt("review", "<test>/review.md", []byte(
		"---\ninputLabel: loop/review\ninProcessLabel: loop/review-in-process\n"+
			"outputLabel: loop/review-done\ntool: gemini\ndefault: code\n---\n"))
	if err != nil {
		t.Fatalf("parsePrompt: %v", err)
	}
	if p.Tool != "gemini" {
		t.Errorf("Tool = %q, want %q (the prompt's own tool must win over the default's)", p.Tool, "gemini")
	}
	if p.Body == "" {
		t.Error("default: code should have supplied the body")
	}
}
