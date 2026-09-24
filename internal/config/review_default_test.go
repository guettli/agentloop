package config

import "testing"

// The shipped review built-in must parse into the shape the loop relies on:
// it reviews the code PR, never resumes itself on PR/issue comments, and
// carries exactly the three verdict routes.
func TestReviewDefaultPrompt(t *testing.T) {
	p, err := LoadDefaultPrompt("review")
	if err != nil {
		t.Fatalf("LoadDefaultPrompt: %v", err)
	}
	if p.InputLabel != "loop/review" || p.OutputLabel != "loop/review-done" {
		t.Errorf("labels = %q/%q", p.InputLabel, p.OutputLabel)
	}
	if !p.ReviewsPR {
		t.Error("reviewsPR must be set: the prompt reviews the code PR, not the issue")
	}
	if p.MaxPRFeedback != 0 {
		t.Errorf("maxPRFeedback = %d, want 0: a comment must not resume the reviewer", p.MaxPRFeedback)
	}
	// The built-in ships no tool: the acpx-config tool names are per repo, so
	// a shipped value would fail validation everywhere it is not declared.
	if p.Tool != "" {
		t.Errorf("tool = %q, want empty in the shipped default", p.Tool)
	}
	want := map[string]string{
		"approve":           "loop/code-done",
		"changes-requested": "loop/code",
		"blocked":           SupervisorLabel,
	}
	for token, target := range want {
		if got := p.Routes[token]; got != target {
			t.Errorf("routes[%q] = %q, want %q", token, got, target)
		}
	}
	if len(p.Routes) != len(want) {
		t.Errorf("routes = %v, want exactly %v", p.Routes, want)
	}
}

// The default prompt set (plan + code + review + the standalone loops) must
// validate as a repo: review's routes name the code prompt's labels, so a
// drift in either prompt's labels has to fail here rather than at runtime.
func TestDefaultPromptSetValidates(t *testing.T) {
	var prompts []*Prompt
	for _, name := range DefaultNames {
		p, err := LoadDefaultPrompt(name)
		if err != nil {
			t.Fatalf("LoadDefaultPrompt(%q): %v", name, err)
		}
		prompts = append(prompts, p)
	}
	r := &Repo{
		Name:    "defaults",
		Config:  &Config{RepoURL: "https://github.com/guettli/agentloop", Usernames: []string{"guettli"}},
		Prompts: prompts,
	}
	if err := r.Validate(); err != nil {
		t.Fatalf("the built-in prompt set must validate as a repo: %v", err)
	}
}
