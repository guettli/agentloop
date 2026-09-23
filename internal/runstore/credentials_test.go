package runstore_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/guettli/agentloop/internal/runstore"
)

// CredentialEntries is the union of every agent's credential paths, in a
// deterministic order with Claude's paths first (so the pre-Gemini archive
// layout is unchanged) and no duplicates.
func TestCredentialEntriesUnion(t *testing.T) {
	got := runstore.CredentialEntries
	want := []string{".claude", ".claude.json", ".gemini"}
	if len(got) != len(want) {
		t.Fatalf("CredentialEntries = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("CredentialEntries = %v, want %v", got, want)
		}
	}
	seen := map[string]bool{}
	for _, e := range got {
		if seen[e] {
			t.Fatalf("CredentialEntries has duplicate %q: %v", e, got)
		}
		seen[e] = true
	}
}

// HasCredential is true only when a real per-agent marker file is present, so a
// bare credential directory (or a run that never authenticated) does not trigger
// a push-back that would clobber the leader's good copy.
func TestHasCredential(t *testing.T) {
	claudeMarker := filepath.Join(".claude", ".credentials.json")
	geminiMarker := filepath.Join(".gemini", "oauth_creds.json")

	tests := []struct {
		name  string
		files []string
		want  bool
	}{
		{"empty home", nil, false},
		{"bare claude dir only", []string{".claude/settings.json"}, false},
		{"bare gemini dir only", []string{".gemini/settings.json"}, false},
		{"claude marker", []string{claudeMarker}, true},
		{"gemini oauth marker", []string{geminiMarker}, true},
		{"gemini api-key .env marker", []string{filepath.Join(".gemini", ".env")}, true},
		{"both markers", []string{claudeMarker, geminiMarker}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			for _, f := range tc.files {
				p := filepath.Join(home, f)
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if got := runstore.HasCredential(home); got != tc.want {
				t.Fatalf("HasCredential(%v) = %v, want %v", tc.files, got, tc.want)
			}
		})
	}
}
