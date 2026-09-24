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
	"io"
	"os"
	"path/filepath"
	"sort"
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
// belongs here when its login lives in a *file* under $HOME that must travel
// with the PV-free worker (issue #1089) rather than on a shared volume:
//
//   - claude — the Max subscription OAuth token, rewritten in place on refresh.
//   - gemini — either the API key the Web UI writes to .gemini/.env (the
//     GEMINI_API_KEY the CLI loads for a trusted workspace) or a "Login with
//     Google" OAuth token at .gemini/oauth_creds.json; the whole .gemini dir is
//     snapshotted so whichever is present travels with the worker.
//
// Agents authenticated purely by a static env var injected from a worker Secret
// need no entry — nothing to snapshot. Adding a new file-authenticated provider
// is a one-line change here: CredentialEntries and HasCredential both derive
// from this map.
var agentCredentials = map[string]agentCredential{
	"claude": {entries: []string{".claude", ".claude.json"}, markers: []string{filepath.Join(".claude", ".credentials.json")}},
	"gemini": {entries: []string{".gemini"}, markers: []string{filepath.Join(".gemini", ".env"), filepath.Join(".gemini", "oauth_creds.json")}},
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
