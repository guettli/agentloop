package runstore_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/runstore"
	"github.com/guettli/agentloop/internal/sessionsnap"
)

// CredentialEntries is the union of every file-authenticated agent's credential
// paths, in a deterministic order and with no duplicates. gemini is NOT here: it
// authenticates from the GEMINI_API_KEY worker-env Secret, not a synced file.
func TestCredentialEntriesUnion(t *testing.T) {
	got := runstore.CredentialEntries
	want := []string{".claude/.credentials.json", ".claude/.agentloop-setup-token.json", ".claude/settings.json", ".claude.json"}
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

// CredentialPushEntries is exactly the refreshable marker file: the only path a
// worker may write back into the leader's $HOME (issue #1542). Widening it is a
// security decision, so this pins the list.
func TestCredentialPushEntries(t *testing.T) {
	got := runstore.CredentialPushEntries
	want := filepath.Join(".claude", ".credentials.json")
	if len(got) != 1 || got[0] != want {
		t.Fatalf("CredentialPushEntries = %v, want [%s]", got, want)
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

// CredentialFreshness is the ordering PutCredential uses to decide whether a
// worker's push supersedes the leader's copy (#1419). Anything it cannot read as
// a positive expiry must report ok=false, so such a credential can never be
// judged newer than what the leader already holds — the safe direction.
func TestCredentialFreshness(t *testing.T) {
	now := time.Now()
	soon := now.Add(8 * time.Hour).UnixMilli()
	absurd := now.Add(10 * 365 * 24 * time.Hour).UnixMilli()
	for _, tc := range []struct {
		name   string
		body   string // "" ⇒ write no file
		wantMS int64
		wantOK bool
		noHome bool
	}{
		{name: "no file", wantOK: false},
		{name: "empty home", noHome: true, wantOK: false},
		{name: "malformed json", body: `{`, wantOK: false},
		{name: "no claudeAiOauth block", body: `{"other":{"expiresAt":5}}`, wantOK: false},
		{name: "zero expiry", body: `{"claudeAiOauth":{"expiresAt":0}}`, wantOK: false},
		{name: "negative expiry", body: `{"claudeAiOauth":{"expiresAt":-1}}`, wantOK: false},
		{name: "positive expiry", body: fmt.Sprintf(`{"claudeAiOauth":{"expiresAt":%d}}`, soon), wantMS: soon, wantOK: true},
		// Beyond the believable horizon: treated as corrupt, NOT as an unbeatable
		// "newest". Otherwise no push could ever be promoted again and the fleet
		// would be stuck on a credential whose refreshToken later rotations kill.
		{name: "absurd far-future expiry", body: fmt.Sprintf(`{"claudeAiOauth":{"expiresAt":%d}}`, absurd), wantOK: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var home string
			if !tc.noHome {
				home = t.TempDir()
				if tc.body != "" {
					p := filepath.Join(home, ".claude", ".credentials.json")
					if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(p, []byte(tc.body), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			ms, ok := runstore.CredentialFreshness(home, now)
			if ok != tc.wantOK || ms != tc.wantMS {
				t.Errorf("CredentialFreshness = (%d, %v), want (%d, %v)", ms, ok, tc.wantMS, tc.wantOK)
			}
		})
	}
}

// TestCredentialFreshnessSingleAgentAssumption is a tripwire, not a behaviour
// test. CredentialFreshness orders pushes by the CLAUDE accessToken's expiry
// alone, which is sound only while claude is the single file-authenticated
// agent. Add a second one and the credential archive carries two independent
// credentials: a push that refreshes only the new agent's would be judged "not
// newer" by claude's expiry and silently discarded, so that agent's refresh
// would never persist.
//
// If this fails because CredentialEntries grew, revisit CredentialFreshness and
// PutCredential together — do not just update the expectation.
func TestCredentialFreshnessSingleAgentAssumption(t *testing.T) {
	for _, e := range runstore.CredentialEntries {
		if e != ".claude.json" && !strings.HasPrefix(e, ".claude/") {
			t.Fatalf("CredentialEntries = %v; %q is not a claude path, so a file-authenticated "+
				"agent was added and the claude-only ordering in CredentialFreshness no longer "+
				"covers every credential in the archive (see this test's doc comment)",
				runstore.CredentialEntries, e)
		}
	}
}

// The credential blob is an allow-list: the leader's conversation transcripts
// (projects/), history and caches under ~/.claude must never reach a worker
// (issue C1). The leader's legacy projects/ alone was 470 MB, and shipping it
// let every worker read every repo's conversations.
func TestCredentialEntriesExcludeTranscripts(t *testing.T) {
	home := t.TempDir()
	for _, f := range []string{
		".claude/.credentials.json", ".claude/settings.json", ".claude.json",
		".claude/projects/-data-agentloop-other-issues-1/s.jsonl",
		".claude/history.jsonl", ".claude/shell-snapshots/x.sh", ".claude/cache/c",
	} {
		p := filepath.Join(home, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	if err := sessionsnap.PackEntries(home, runstore.CredentialEntries, &buf); err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir()
	if err := sessionsnap.Unpack(&buf, dest); err != nil {
		t.Fatal(err)
	}
	var got []string
	if err := filepath.Walk(dest, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			rel, _ := filepath.Rel(dest, p)
			got = append(got, filepath.ToSlash(rel))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sort.Strings(got)
	want := []string{".claude.json", ".claude/.credentials.json", ".claude/settings.json"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("credential blob carries %v, want only %v", got, want)
	}
}
