package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func selectedAuthType(t *testing.T, home string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(home, ".gemini", "settings.json"))
	if err != nil {
		t.Fatalf("read settings.json: %v", err)
	}
	var s map[string]any
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatalf("settings.json not JSON: %v", err)
	}
	sec, _ := s["security"].(map[string]any)
	auth, _ := sec["auth"].(map[string]any)
	v, _ := auth["selectedType"].(string)
	return v
}

// Without this pin, `gemini --acp` returns "Authentication required" even with
// GEMINI_API_KEY set (verified against gemini-cli 0.60.0).
func TestEnsureGeminiAPIKeyAuthCreatesSettings(t *testing.T) {
	home := t.TempDir()
	if err := ensureGeminiAPIKeyAuth(home); err != nil {
		t.Fatal(err)
	}
	if got := selectedAuthType(t, home); got != "gemini-api-key" {
		t.Fatalf("selectedType = %q, want gemini-api-key", got)
	}
	// 0600 — it lives beside credential material.
	fi, err := os.Stat(filepath.Join(home, ".gemini", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("settings.json perm = %o, want 600", perm)
	}
}

func TestEnsureGeminiAPIKeyAuthPreservesOtherSettings(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".gemini")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"),
		[]byte(`{"ui":{"theme":"dark"},"security":{"auth":{"other":"keep"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureGeminiAPIKeyAuth(home); err != nil {
		t.Fatal(err)
	}
	if got := selectedAuthType(t, home); got != "gemini-api-key" {
		t.Fatalf("selectedType = %q", got)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "settings.json"))
	var s map[string]any
	_ = json.Unmarshal(data, &s)
	if ui, _ := s["ui"].(map[string]any); ui["theme"] != "dark" {
		t.Fatalf("unrelated setting lost: %s", data)
	}
	if auth, _ := s["security"].(map[string]any)["auth"].(map[string]any); auth["other"] != "keep" {
		t.Fatalf("sibling auth key lost: %s", data)
	}
}

func TestEnsureGeminiAPIKeyAuthRefusesNonJSON(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".gemini")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	original := "// comments — gemini allows them but Go's json can't round-trip\n{\"ui\":{}}\n"
	sp := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(sp, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	err := ensureGeminiAPIKeyAuth(home)
	if err == nil || !strings.Contains(err.Error(), "not plain JSON") {
		t.Fatalf("want refuse error, got %v", err)
	}
	if got, _ := os.ReadFile(sp); string(got) != original {
		t.Fatalf("settings.json was modified: %s", got)
	}
}
