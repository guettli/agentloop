package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/configdb"
)

// TestWebhookInfoPrintsURLAndSecret verifies the operator-facing help text.
func TestWebhookInfoPrintsURLAndSecret(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "config.db")
	store, err := configdb.Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	repo := minimalRepo("demo")
	repo.Config.WebhookSecret = "this-is-a-long-secret"
	if err := store.UpsertRepo(context.Background(), repo); err != nil {
		t.Fatalf("UpsertRepo: %v", err)
	}
	_ = store.Close()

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
	dbPath := filepath.Join(t.TempDir(), "config.db")
	upsertMinimalRepos(t, dbPath, "demo")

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
