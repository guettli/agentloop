// Package runstore is the storage seam between the leader (scheduler) and the
// per-issue worker (acpx) Pod. It abstracts exactly the worker-visible files
// that today live on the ReadWriteMany PVC mounted at /data in every Pod:
// the leader→worker inputs (prompt.md, acpx-config), the worker→leader outputs
// (output.json, stderr) and the acpx session snapshot.
//
// The goal (see issue #1089) is to move every byte a worker reads or writes off
// the shared volume so worker Pods can carry no PersistentVolume at all and the
// leader's PVC can be narrowed from RWX to RWO. This package introduces the
// interface and the byte-for-byte filesystem backend; a gRPC backend (worker
// dials the leader), the --storage-backend selector and the run reference it
// keys commits by land in a later phase, when main() actually reaches them (the
// deadcode gate rejects shipping that API before it is wired). The gRPC service
// contract is sketched in runstore.proto.
//
// Keys. A run lives in the directory <loop>/issues/<N>/run-<ts> — the same run
// directory the leader creates today (see meta.Store.CreateRun). The filesystem
// backend operates on that absolute run directory directly; the future gRPC
// backend maps it to a run reference on the leader side and keys idempotent
// commits by it.
package runstore

import "io"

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

// CredentialEntries are the paths, relative to the leader's (and worker's)
// $HOME, that make up the Claude auth store: the OAuth token dir and the account
// identity file. The credential blob a PV-free worker pulls/pushes is a tar.gz of
// exactly these.
var CredentialEntries = []string{".claude", ".claude.json"}

// CredentialSyncer transfers the fleet-global Claude credential between a
// PV-free worker and the leader. It is separate from RunStore because the
// credential is NOT keyed by a run: there is one credential per leader. Only the
// grpc backend implements it — in fs mode the credential lives on the shared
// volume and needs no transfer, so the worker skips the sync entirely.
type CredentialSyncer interface {
	// GetCredential streams the leader's Claude credential archive (tar.gz of
	// CredentialEntries under $HOME). The caller closes the returned reader. An
	// unauthenticated leader yields a valid empty archive, not an error.
	GetCredential() (io.ReadCloser, error)
	// PutCredential streams a credential archive back to the leader, which
	// overwrites its durable copy so an in-run OAuth refresh persists.
	PutCredential(r io.Reader) error
}
