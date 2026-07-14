package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestPromptMarshalRoundTrip serializes a Prompt with mostly-non-default
// values and checks LoadPrompt reads them back. Fields at their package
// default are elided so the exported file stays close to what an operator
// wrote.
func TestPromptMarshalRoundTrip(t *testing.T) {
	p := &Prompt{
		Name:                        "code",
		InputLabel:                  "loop/code",
		InProcessLabel:              "loop/code-in-process",
		OutputLabel:                 "loop/code-done",
		OpenOnly:                    true,
		Concurrency:                 DefaultConcurrency,
		Timeout:                     45 * time.Minute,
		MaxRestarts:                 5,
		MaxInfraRetries:             DefaultMaxInfraRetries,
		MaxTimeouts:                 DefaultMaxTimeouts,
		CIGateLabel:                 "loop/code-ci-pending",
		MaxCIFixes:                  DefaultMaxCIFixes,
		CIPendingTimeout:            DefaultCIPendingTimeout,
		MaxIssueUpdates:             DefaultMaxIssueUpdates,
		MaxPRFeedback:               DefaultMaxPRFeedback,
		CIPassLabel:                 "loop/code",
		AutoMergeLabel:              "automerge",
		WaitingForReviewLabel:       DefaultWaitingForReviewLabel,
		MergeMethod:                 DefaultMergeMethod,
		MaxConflictFixes:            DefaultMaxConflictFixes,
		MergeFixConcurrency:         DefaultMergeFixConcurrency,
		MaxUnknownMergeabilityPolls: DefaultMaxUnknownMergeabilityPolls,
		Routes:                      map[string]string{"go": "loop/plan"},
		Body:                        "Please code issue {{number}}.",
	}
	data, err := p.Marshal()
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	// The default WaitingForReviewLabel is elided when AutoMergeLabel is set:
	// the loader re-applies it, and re-emitting it would drift a user's file.
	if strings.Contains(string(data), "waitingForReviewLabel:") {
		t.Errorf("default waitingForReviewLabel should be elided, got:\n%s", data)
	}
	// Non-default timeout must round-trip.
	if !strings.Contains(string(data), "timeout: 45m") {
		t.Errorf("timeout 45m should be present, got:\n%s", data)
	}

	path := filepath.Join(t.TempDir(), "code.md")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt(marshaled): %v\n---\n%s", err, string(data))
	}
	if loaded.InputLabel != p.InputLabel || loaded.OutputLabel != p.OutputLabel {
		t.Errorf("labels drifted: %+v", loaded)
	}
	if loaded.Timeout != p.Timeout {
		t.Errorf("Timeout = %s, want %s", loaded.Timeout, p.Timeout)
	}
	if loaded.MaxRestarts != p.MaxRestarts {
		t.Errorf("MaxRestarts = %d, want %d", loaded.MaxRestarts, p.MaxRestarts)
	}
	if loaded.AutoMergeLabel != p.AutoMergeLabel {
		t.Errorf("AutoMergeLabel = %q, want %q", loaded.AutoMergeLabel, p.AutoMergeLabel)
	}
	if loaded.WaitingForReviewLabel != DefaultWaitingForReviewLabel {
		t.Errorf("WaitingForReviewLabel should default after round-trip, got %q", loaded.WaitingForReviewLabel)
	}
	if loaded.Body != p.Body {
		t.Errorf("Body = %q, want %q", loaded.Body, p.Body)
	}
	if loaded.Routes["go"] != "loop/plan" {
		t.Errorf("Routes lost: %v", loaded.Routes)
	}
}

// TestPromptValidateExposesInternalRules covers the exported wrapper for the
// prompt validator: it should trip on missing labels, an out-of-namespace
// autoMergeLabel and an invalid mergeMethod.
func TestPromptValidateExposesInternalRules(t *testing.T) {
	valid := Prompt{
		InputLabel:                  "loop/x",
		InProcessLabel:              "loop/x-in-process",
		OutputLabel:                 "loop/x-done",
		Concurrency:                 1,
		Timeout:                     time.Minute,
		MergeMethod:                 DefaultMergeMethod,
		MaxRestarts:                 0,
		MaxInfraRetries:             0,
		MaxTimeouts:                 0,
		MaxCIFixes:                  0,
		MaxIssueUpdates:             0,
		MaxPRFeedback:               0,
		MaxConflictFixes:            0,
		MergeFixConcurrency:         1,
		MaxUnknownMergeabilityPolls: 0,
		Body:                        "hi",
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid prompt rejected: %v", err)
	}

	p := valid
	p.InputLabel = ""
	if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "inputLabel") {
		t.Errorf("missing inputLabel should error, got: %v", err)
	}

	p = valid
	p.AutoMergeLabel = "loop/automerge" // inside the reserved namespace
	if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "autoMergeLabel") {
		t.Errorf("namespaced autoMergeLabel should error, got: %v", err)
	}

	p = valid
	p.MergeMethod = "bogus"
	if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "mergeMethod") {
		t.Errorf("invalid mergeMethod should error, got: %v", err)
	}

	p = valid
	p.Body = ""
	if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "body") {
		t.Errorf("empty body should error, got: %v", err)
	}
}

// TestRepoValidateExposesCrossPromptChecks confirms Repo.Validate enforces
// the same cross-prompt invariants LoadRepo does — in particular, unique
// labels across the whole repo.
func TestRepoValidateExposesCrossPromptChecks(t *testing.T) {
	plan := &Prompt{
		Name:                "plan",
		InputLabel:          "loop/plan",
		InProcessLabel:      "loop/plan-in-process",
		OutputLabel:         "loop/plan-done",
		Concurrency:         1,
		Timeout:             time.Minute,
		MergeMethod:         DefaultMergeMethod,
		MergeFixConcurrency: 1,
		Body:                "plan",
	}
	code := &Prompt{
		Name:                "code",
		InputLabel:          "loop/code",
		InProcessLabel:      "loop/code-in-process",
		OutputLabel:         "loop/code-done",
		Concurrency:         1,
		Timeout:             time.Minute,
		MergeMethod:         DefaultMergeMethod,
		MergeFixConcurrency: 1,
		Body:                "code",
	}

	good := &Repo{Name: "r", Dir: "/tmp/r", Prompts: []*Prompt{plan, code}}
	if err := good.Validate(); err != nil {
		t.Fatalf("valid repo rejected: %v", err)
	}

	// Empty prompt list must fail — Repo.Validate is the check that lets
	// alternate loaders (e.g. configdb) reuse LoadRepo's rules.
	empty := &Repo{Name: "r", Dir: "/tmp/r"}
	if err := empty.Validate(); err == nil || !strings.Contains(err.Error(), "no prompts") {
		t.Errorf("empty repo should fail with 'no prompts', got: %v", err)
	}

	// Duplicate label across two prompts must fail.
	dupPlan := *plan
	dupPlan.OutputLabel = "loop/code" // collides with code.InputLabel
	dup := &Repo{Name: "r", Dir: "/tmp/r", Prompts: []*Prompt{&dupPlan, code}}
	if err := dup.Validate(); err == nil || !strings.Contains(err.Error(), "loop/code") {
		t.Errorf("label collision should fail, got: %v", err)
	}
}
