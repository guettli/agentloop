package config

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// reviewPair builds the documented review wiring: a code prompt that hands its
// green PR to a review prompt via ciPassLabel, plus the review prompt itself.
func reviewPair(codeTool, reviewTool string) *Repo {
	return &Repo{
		Name: "acme/widget",
		Prompts: []*Prompt{
			{
				Name:           "code",
				InputLabel:     "loop/code",
				InProcessLabel: "loop/code-in-process",
				OutputLabel:    "loop/code-done",
				CIPassLabel:    "loop/review",
				Tool:           codeTool,
			},
			{
				Name:           "review",
				InputLabel:     "loop/review",
				InProcessLabel: "loop/review-in-process",
				OutputLabel:    "loop/review-done",
				ReviewsPR:      true,
				Routes:         map[string]string{"approve": "loop/code-done", "changes-requested": "loop/code"},
				Tool:           reviewTool,
			},
		},
	}
}

// captureWarn runs fn with the default logger redirected and returns what it
// logged.
func captureWarn(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)
	fn()
	return buf.String()
}

func TestValidateWarnsWhenReviewRunsOnTheCodingAgent(t *testing.T) {
	// The shape a repo lands in by adopting the built-in review prompt without
	// adding a tool: of its own — both phases resolve to the base agent.
	r := reviewPair("", "")
	r.AcpxConfigYAML = DefaultAcpxConfigYAML
	logged := captureWarn(t, func() {
		if err := r.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
	})
	if !strings.Contains(logged, "same agent") {
		t.Fatalf("expected a same-agent-review warning, got:\n%s", logged)
	}
	for _, want := range []string{"reviewPrompt=review", "codePrompt=code", "agent=claude", "docs/features.md"} {
		if !strings.Contains(logged, want) {
			t.Errorf("warning does not mention %q:\n%s", want, logged)
		}
	}
}

func TestValidateQuietWhenReviewRunsOnAnotherAgent(t *testing.T) {
	r := reviewPair("", "gemini")
	r.AcpxConfigYAML = "agent: claude\ntools:\n  - name: gemini\n    label: ai/gemini\n    agent: gemini\n    globalArgs: [--approve-all]\n"
	logged := captureWarn(t, func() {
		if err := r.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
	})
	if strings.Contains(logged, "same agent") {
		t.Fatalf("a gemini review on a claude base must not warn, got:\n%s", logged)
	}
}

func TestValidateWarnsWhenBothPhasesNameTheSameToolAgent(t *testing.T) {
	// Distinct tools are not enough: what matters is the agent they resolve to.
	r := reviewPair("fast", "careful")
	r.AcpxConfigYAML = "agent: claude\ntools:\n  - name: fast\n    label: ai/fast\n    agent: claude\n" +
		"  - name: careful\n    label: ai/careful\n    agent: claude\n    model: opus\n"
	logged := captureWarn(t, func() {
		if err := r.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
	})
	if !strings.Contains(logged, "same agent") {
		t.Fatalf("two tools on one agent must still warn, got:\n%s", logged)
	}
}

func TestValidateQuietWithoutAReviewPrompt(t *testing.T) {
	// No reviewsPR prompt: nothing to say, and no acpx-config parse either —
	// a repo with an empty one must not start logging because of this check.
	r := reviewPair("", "")
	r.Prompts[1].ReviewsPR = false
	r.AcpxConfigYAML = ""
	logged := captureWarn(t, func() {
		if err := r.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
	})
	if logged != "" {
		t.Fatalf("expected no log output, got:\n%s", logged)
	}
}

func TestValidateQuietWhenReviewIsNotFedByAnotherPrompt(t *testing.T) {
	// A review prompt nothing routes into is driven by hand; comparing it to
	// every other prompt in the repo would be noise.
	r := reviewPair("", "")
	r.Prompts[0].CIPassLabel = ""
	r.AcpxConfigYAML = DefaultAcpxConfigYAML
	logged := captureWarn(t, func() {
		if err := r.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
	})
	if logged != "" {
		t.Fatalf("expected no log output, got:\n%s", logged)
	}
}
