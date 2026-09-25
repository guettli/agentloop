package runstore_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/guettli/agentloop/internal/runstore"
)

// CredentialEntries is the union of every file-authenticated agent's credential
// paths, in a deterministic order and with no duplicates. gemini is NOT here: it
// authenticates from the GEMINI_API_KEY worker-env Secret, not a synced file.
func TestCredentialEntriesUnion(t *testing.T) {
	got := runstore.CredentialEntries
	want := []string{".claude", ".claude.json"}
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

	tests := []struct {
		name  string
		files []string
		want  bool
	}{
		{"empty home", nil, false},
		{"bare claude dir only", []string{".claude/settings.json"}, false},
		{"claude marker", []string{claudeMarker}, true},
		// gemini is env-authed (not in the credential set), so a .gemini file
		// must NOT count as a syncable credential.
		{"gemini files ignored", []string{filepath.Join(".gemini", ".env"), filepath.Join(".gemini", "oauth_creds.json")}, false},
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
