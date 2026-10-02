package runstore_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/runstore"
	"github.com/guettli/agentloop/internal/sessionsnap"
)

// Delivery of the long-lived `claude setup-token` to PV-free workers (issue
// #1352). The whole reason the token is stored INSIDE $HOME/.claude is that
// CredentialEntries already packs that directory, so the token rides the one
// audited credential path Claude auth already uses — no new RPC, no second
// Secret, and nothing that could disagree with .credentials.json about what the
// fleet is authenticated as.
//
// Nothing else fails if that stops being true: move the token out of .claude/
// and the agent-side tests all still pass while every worker silently runs
// unauthenticated. This file is the test that notices.

// TestCredentialArchiveCarriesSetupToken is the delivery round trip: what the
// leader serves over GetCredential must put the token where the worker's
// buildCmdEnv reads it from.
func TestCredentialArchiveCarriesSetupToken(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	leader := t.TempDir()

	rec, err := agent.NewClaudeSetupToken("sk-ant-oat01-managed-token", now,
		now.Add(300*24*time.Hour), agent.ClaudeSetupTokenSourceOperator)
	if err != nil {
		t.Fatal(err)
	}
	if err := agent.WriteClaudeSetupToken(leader, rec); err != nil {
		t.Fatal(err)
	}

	// The archive the RunStore builds for a worker (see Server.GetCredential).
	var buf bytes.Buffer
	if err := sessionsnap.PackEntries(leader, runstore.CredentialEntries, &buf); err != nil {
		t.Fatalf("PackEntries: %v", err)
	}
	worker := t.TempDir()
	if err := sessionsnap.Unpack(bytes.NewReader(buf.Bytes()), worker); err != nil {
		t.Fatalf("Unpack: %v", err)
	}

	got, ok := agent.ReadClaudeSetupToken(worker)
	if !ok {
		t.Fatal("the worker has no setup-token after the credential restore; every run would fail auth")
	}
	if got.Token != rec.Token {
		t.Errorf("worker token = %q, want the leader's", got.Token)
	}
	if !got.ExpiresAt.Equal(rec.ExpiresAt) || got.ExpiresAtSource != rec.ExpiresAtSource {
		t.Errorf("worker expiry = %v/%q, want %v/%q — the worker preflight decides on these",
			got.ExpiresAt, got.ExpiresAtSource, rec.ExpiresAt, rec.ExpiresAtSource)
	}
	// The restored file must stay operator-only on the worker too.
	info, err := os.Stat(filepath.Join(worker, ".claude", ".agentloop-setup-token.json"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		t.Errorf("restored token mode = %v, want no group/other access", perm)
	}
}

// TestSetupTokenOnlyWorkerDoesNotPush pins the push-back behaviour that keeps a
// setup-token leader safe. A worker whose only credential is the setup-token has
// nothing to refresh — the token is static and carries no refreshToken — so it
// must not push a credential archive back. If it did, the leader's good store
// would be overwritten by whatever an ephemeral Pod happened to hold.
//
// Both gates are checked because they fail in opposite directions: HasCredential
// is what the worker consults before pushing at all, and CredentialFreshness is
// what the leader uses to decide whether an arriving push supersedes its copy.
func TestSetupTokenOnlyWorkerDoesNotPush(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	worker := t.TempDir()
	rec, err := agent.NewClaudeSetupToken("sk-ant-oat01-managed-token", now,
		now.Add(300*24*time.Hour), agent.ClaudeSetupTokenSourceOperator)
	if err != nil {
		t.Fatal(err)
	}
	if err := agent.WriteClaudeSetupToken(worker, rec); err != nil {
		t.Fatal(err)
	}

	// The token is not a per-agent marker: it is not .credentials.json, which
	// is the file a refresh rewrites and the only thing worth pushing back.
	if runstore.HasCredential(worker) {
		t.Error("a setup-token-only worker reports a pushable credential; its push would " +
			"overwrite the leader's store with a credential nothing refreshed")
	}
	// And even if such an archive arrived, it could never be promoted: there is
	// no accessToken expiry to judge it newer by, and ok=false is the safe
	// direction (#1419).
	if _, ok := runstore.CredentialFreshness(worker, now); ok {
		t.Error("a setup-token-only home reported a freshness ordering; a push could be promoted over the leader's copy")
	}

	// A worker that ALSO has the restored session file behaves exactly as
	// before — setup-token mode must not disable the ordinary OAuth push-back
	// for a fleet that is still on .credentials.json underneath.
	creds := filepath.Join(worker, ".claude", ".credentials.json")
	body := `{"claudeAiOauth":{"accessToken":"a","expiresAt":` +
		strconv.FormatInt(now.Add(8*time.Hour).UnixMilli(), 10) + `}}`
	if err := os.WriteFile(creds, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if !runstore.HasCredential(worker) {
		t.Error("a session file alongside the token must still be pushable")
	}
	if _, ok := runstore.CredentialFreshness(worker, now); !ok {
		t.Error("a session file alongside the token must still be orderable")
	}
}
