package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestWebhookInfoPrintsURLAndSecret verifies the operator-facing help text.
func TestWebhookInfoPrintsURLAndSecret(t *testing.T) {
	loopDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(loopDir, "demo", "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "config.yaml"),
		[]byte("repoURL: https://github.com/guettli/agentloop\nusernames: [alice]\nwebhookSecret: this-is-a-long-secret\n"),
		0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "prompts", "plan.md"),
		[]byte("---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-in-process\noutputLabel: loop/plan-done\n---\nbody\n"),
		0o644); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "config.db")
	if err := configImport(context.Background(), &bytes.Buffer{}, loopDir, dbPath); err != nil {
		t.Fatalf("configImport: %v", err)
	}

	cmd := newWebhookCmd()
	out := &bytes.Buffer{}
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs([]string{"info", "demo", "--config-db", dbPath, "--base-url", "https://agentloop.example.com"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"https://agentloop.example.com/webhooks/demo",
		"this-is-a-long-secret",
		"application/json",
		"Issues",
		"Pull requests",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q\n--- got ---\n%s", want, got)
		}
	}
}

func TestWebhookInfoWithoutSecretShowsHint(t *testing.T) {
	loopDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(loopDir, "demo", "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "config.yaml"),
		[]byte("repoURL: https://github.com/guettli/agentloop\nusernames: [alice]\n"),
		0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "prompts", "plan.md"),
		[]byte("---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-in-process\noutputLabel: loop/plan-done\n---\nbody\n"),
		0o644); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "config.db")
	if err := configImport(context.Background(), &bytes.Buffer{}, loopDir, dbPath); err != nil {
		t.Fatalf("configImport: %v", err)
	}

	cmd := newWebhookCmd()
	out := &bytes.Buffer{}
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs([]string{"info", "demo", "--config-db", dbPath})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out.String(), "unset") {
		t.Errorf("expected 'unset' hint in output, got:\n%s", out.String())
	}
}
