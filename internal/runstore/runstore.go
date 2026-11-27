// Package runstore is the storage seam between the leader and the per-issue
// worker (acpx) Pod. It abstracts the worker-visible files exchanged for a run:
// the leader→worker inputs (prompt.md, acpx-config), the worker→leader outputs
// (output.json, stderr) and the acpx session snapshot.
//
// PV-free workers (issue #1089) carry no PersistentVolume: they route every
// byte over gRPC to the leader, which holds the only PVC (RWO). The gRPC service
// contract lives in runstore.proto.
//
// Keys. A run lives in the directory <loop>/issues/<N>/run-<ts> — the same run
// directory the leader creates (see meta.Store.CreateRun). The client maps it to
// a run reference on the leader side and keys idempotent commits by it.
package runstore

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// File names written inside a run directory. These mirror the constants the
// agent package has always used; runstore is the single source of truth so the
// filesystem and gRPC backends agree on the layout.
const (
	// PromptFile is the rendered prompt the leader stages for the worker.
	PromptFile = "prompt.md"
	// ConfigFile is the acpx-config the leader stages for the worker to load
	// via --acpx-config.
	ConfigFile = "acpx-config"
	// OutputFile receives the agent's stdout (the acpx JSON output stream).
	OutputFile = "output.json"
	// StderrFile receives the agent's stderr.
	StderrFile = "stderr"
	// SessionSnapshotFile holds the tar-gzipped acpx session store
	// ($HOME/.acpx/sessions) captured after a run.
	SessionSnapshotFile = "session.tar.gz"
	// ModelUsageFile holds the run's token usage as the daemon's model proxy
	// measured it (#1585 step 4). Only the leader writes it; a worker cannot.
	ModelUsageFile = "model-usage.json"
)

// RunStore abstracts the worker-visible files of a single run directory. The
// leader stages inputs (PutPrompt/PutConfig) and reads back outputs
// (GetOutput); the worker reads inputs (GetPrompt/GetConfig), streams outputs
// (OutputWriter/StderrWriter) and round-trips its session snapshot
// (Put/GetSessionSnapshot). Every method identifies the run by its absolute
// run directory; a future gRPC backend maps that to a run reference on the wire.
type RunStore interface {
	// PutPrompt writes content as the run's prompt file and returns its path.
	PutPrompt(runDir, content string) (string, error)
	// PutConfig writes the marshalled acpx-config bytes and returns its path.
	PutConfig(runDir string, data []byte) (string, error)
	// GetPrompt reads the run's prompt file.
	GetPrompt(runDir string) ([]byte, error)
	// GetConfig reads the run's acpx-config file.
	GetConfig(runDir string) ([]byte, error)

	// OutputWriter opens the run's output.json for writing (truncating).
	OutputWriter(runDir string) (io.WriteCloser, error)
	// StderrWriter opens the run's stderr file for writing (truncating).
	StderrWriter(runDir string) (io.WriteCloser, error)
	// GetOutput reads the run's output.json.
	GetOutput(runDir string) ([]byte, error)

	// PutSessionSnapshot stores the tar-gzipped acpx session store for the run.
	PutSessionSnapshot(runDir string, r io.Reader) error
	// GetSessionSnapshot opens the run's stored session snapshot. The caller
	// closes the returned reader.
	GetSessionSnapshot(runDir string) (io.ReadCloser, error)
}

// agentCredential describes where an acpx agent persists its login under $HOME.
// entries are the paths packed into the credential blob a PV-free worker pulls
// from and pushes back to the leader; markers are the files whose presence
// proves a *usable* credential exists (any one is enough), so a failed auth
// never clobbers the leader's good copy with an empty push.
type agentCredential struct {
	entries []string
	markers []string
}

// agentCredentials maps an acpx agent name to its credential layout. An agent
// belongs here ONLY when its login lives in a *file* under $HOME that must
// travel with the PV-free worker (issue #1089) rather than on a shared volume:
//
//   - claude — the Max subscription OAuth token, rewritten in place on refresh.
//
// Agents authenticated by a static env var injected from a worker Secret need
// NO entry — nothing to snapshot. gemini is one such: its GEMINI_API_KEY is
// delivered via the agentloop-worker-env Secret, so it must NOT be listed here.
// (It briefly was, which shipped the leader's entire ~/.gemini tree —
// antigravity-cli state and an OAuth token, ~1700 files — into every worker's
// credential blob and broke the credential restore; removed.) Adding a new
// file-authenticated provider is a one-line change here; CredentialEntries and
// HasCredential both derive from this map.
//
// The claude entries are an allow-list of files, never the .claude directory:
// the leader's ~/.claude also holds projects/ (every repo's conversation
// transcripts — 470 MB left over from the PVC era), history, shell snapshots
// and caches. Shipping the directory sent all of that, ~124 MB gzipped, to
// every worker on every run and let any worker read every other repo's
// conversations (issue C1). A worker's own session transcripts travel in its
// envsnap session snapshot instead.
var agentCredentials = map[string]agentCredential{
	"claude": {
		entries: []string{
			filepath.Join(".claude", ".credentials.json"),
			filepath.Join(".claude", ".agentloop-setup-token.json"),
			filepath.Join(".claude", "settings.json"),
			".claude.json",
		},
		markers: []string{filepath.Join(".claude", ".credentials.json")},
	},
}

// CredentialEntries are the paths, relative to the leader's (and worker's)
// $HOME, that make up the fleet-global agent auth store: the union of every
// agent's credential paths in agentCredentials. The credential blob a PV-free
// worker pulls/pushes is a tar.gz of exactly these; PackEntries skips any that
// are absent, so a leader authenticated for only one agent still produces a
// valid, minimal archive.
//
// Trade-off (accepted): the blob is one fleet-global archive the leader serves
// to every worker via a single GetCredential RPC that does not know which agent
// the caller will run, so a gemini-only worker also receives the .claude token
// and vice versa. Workers are already trusted with the leader's credentials, so
// this widening is acceptable; scoping the archive per run would require
// threading the run's agent through the credential RPC.
var CredentialEntries = derivedCredentialEntries()

// derivedCredentialEntries flattens agentCredentials into a deduplicated,
// deterministically ordered path list. Agents are visited by sorted name (map
// iteration order is not stable) so the archive layout does not vary run to run.
func derivedCredentialEntries() []string {
	names := make([]string, 0, len(agentCredentials))
	for n := range agentCredentials {
		names = append(names, n)
	}
	sort.Strings(names)
	seen := map[string]bool{}
	var out []string
	for _, n := range names {
		for _, e := range agentCredentials[n].entries {
			if !seen[e] {
				seen[e] = true
				out = append(out, e)
			}
		}
	}
	return out
}

// CredentialPushEntries are the only paths, relative to $HOME, a worker may
// push back with PutCredential: each agent's marker file, which is the file an
// in-run CLI refresh rewrites. Everything else in CredentialEntries
// (.claude.json, the setup-token file, settings.json) is leader-owned and
// only ever flows leader → worker.
//
// This is a security boundary, not an optimisation (issue #1542): the leader
// writes an accepted push into its own $HOME, where it later runs git and the
// agent CLI. A worker is untrusted (a prompt-injected agent controls it), so an
// unfiltered push could plant ~/.gitconfig or ~/.claude/settings.json hooks and
// execute code in the leader. The server enforces this list; the worker packs
// only these entries so a legitimate push carries nothing the server drops.
var CredentialPushEntries = derivedCredentialPushEntries()

// derivedCredentialPushEntries flattens every agent's markers, ordered by agent
// name like derivedCredentialEntries.
func derivedCredentialPushEntries() []string {
	names := make([]string, 0, len(agentCredentials))
	for n := range agentCredentials {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []string
	for _, n := range names {
		out = append(out, agentCredentials[n].markers...)
	}
	return out
}

// HasCredential reports whether $HOME holds at least one agent's usable
// credential (a marker file exists). The worker gates its credential push-back
// on this so a run that never established a login cannot overwrite the leader's
// good copy with an empty blob.
func HasCredential(home string) bool {
	for _, c := range agentCredentials {
		for _, m := range c.markers {
			if _, err := os.Stat(filepath.Join(home, m)); err == nil {
				return true
			}
		}
	}
	return false
}

// freshnessAgent is the agent whose credential expiry orders credential pushes.
// See CredentialFreshness; a tripwire test fails if agentCredentials grows past
// the single file-authenticated agent this assumes.
const freshnessAgent = "claude"

// CredentialFreshness reports how new the credential under home is, as the
// Claude OAuth accessToken's expiresAt (ms epoch), and whether one was readable
// at all. It is a *comparable ordering*, not a health check: a credential is
// newer precisely when a refresh (or a fresh login) moved expiresAt forward.
//
// Why an ordering is needed: the leader accepts credential pushes from every
// worker, and a long run finishing late can carry a credential that a shorter,
// later run has already superseded. Claude Code's refresh response may rotate
// the refreshToken (the new one defaults to the previous value only when the
// response omits it), so replaying an older copy over a newer one can persist a
// refreshToken the rotation already invalidated — which costs the whole fleet
// its login until a human reconnects (issue #1419).
//
// A missing, unreadable, malformed or non-positive expiresAt reports ok=false:
// such a credential can never be judged newer than anything, which is the safe
// direction — it means "do not let this overwrite what the leader already has".
//
// KNOWN LIMIT — the ordering is account-blind. "Newest" is not "right": if an
// operator reconnects to a different Claude account while a worker holding the
// OLD account's credential is mid-run, that worker's later refresh carries a
// strictly greater expiry and is promoted, silently reverting the fleet to the
// old account. Last-writer-by-arrival had the same hazard, so this is not a
// regression — but it is now deterministic rather than racy. Closing it means
// comparing oauthAccount.emailAddress from .claude.json (already in the archive)
// and refusing a cross-account push.
func CredentialFreshness(home string, now time.Time) (expiresAt int64, ok bool) {
	if home == "" {
		return 0, false
	}
	agent, known := agentCredentials[freshnessAgent]
	if !known || len(agent.markers) == 0 {
		// Defence in depth: a missing key yields the zero agentCredential, and
		// indexing its nil markers would panic. There is no gRPC recovery
		// interceptor, so a panic here kills the leader daemon and with it the
		// whole fleet. The tripwire test catches the edit that causes this, but
		// the daemon must not be one map key away from dying.
		return 0, false
	}
	data, err := os.ReadFile(filepath.Join(home, agent.markers[0]))
	if err != nil {
		return 0, false
	}
	var wrapper struct {
		ClaudeAiOauth struct {
			ExpiresAt int64 `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal(data, &wrapper); err != nil {
		return 0, false
	}
	exp := wrapper.ClaudeAiOauth.ExpiresAt
	if exp <= 0 {
		return 0, false
	}
	// A nonsense far-future expiry would otherwise be unbeatable, so no push
	// could ever be promoted again. That matters because the first worker
	// refresh rotates the refreshToken server-side, invalidating the one the
	// leader still stores — every later worker would then restore a dead
	// refreshToken with no RPC path back. Treating an absurd value as unreadable
	// makes the state self-clearing: the next real push wins.
	//
	// The horizon is deliberately far looser than the ~8h accessToken and the
	// ~24d refreshToken, so only a corrupt value trips it.
	if time.UnixMilli(exp).After(now.Add(credentialExpiryHorizon)) {
		return 0, false
	}
	return exp, true
}

// credentialExpiryHorizon bounds a believable accessToken expiry. See
// CredentialFreshness: past this, the value is treated as corrupt rather than
// as an unbeatable "newest".
const credentialExpiryHorizon = 90 * 24 * time.Hour

// CredentialSyncer transfers the fleet-global agent credential between a
// PV-free worker and the leader. It is separate from RunStore because the
// credential is NOT keyed by a run: there is one credential per leader.
type CredentialSyncer interface {
	// GetCredential streams the leader's agent credential archive (tar.gz of
	// CredentialEntries under $HOME). The caller closes the returned reader. An
	// unauthenticated leader yields a valid empty archive, not an error.
	GetCredential() (io.ReadCloser, error)
	// PutCredential streams a credential archive back to the leader, which
	// overwrites its durable copy so an in-run OAuth refresh persists.
	PutCredential(r io.Reader) error
}
