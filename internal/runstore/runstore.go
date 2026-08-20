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
// dials the leader) lands in a later phase behind --storage-backend=grpc. The
// gRPC service contract is documented in runstore.proto.
//
// Keys. A run is identified by a RunRef{loop, issue, runTs} whose on-disk
// layout is <loop>/issues/<N>/run-<ts> — the same run directory the leader
// creates today (see meta.Store.CreateRun). The filesystem backend operates on
// the absolute run directory directly; the gRPC backend maps a RunRef to that
// directory on the leader side and keys idempotent commits by it.
package runstore

import (
	"fmt"
	"io"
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
// run directory; a gRPC backend maps that to a RunRef on the wire.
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

// Backend selects a RunStore implementation. The rollout (issue #1089) is
// staged behind --storage-backend: "fs" is the default until the gRPC path is
// proven, then the default flips to "grpc" and "fs" is deleted.
type Backend string

const (
	// BackendFS keeps today's behaviour: every file lives on the shared
	// filesystem (the RWX PVC).
	BackendFS Backend = "fs"
	// BackendGRPC routes the worker↔leader data path over gRPC. Implemented in
	// a later phase.
	BackendGRPC Backend = "grpc"
)

// ParseBackend validates a --storage-backend value.
func ParseBackend(s string) (Backend, error) {
	switch Backend(s) {
	case BackendFS:
		return BackendFS, nil
	case BackendGRPC:
		return BackendGRPC, nil
	default:
		return "", fmt.Errorf("runstore: unknown storage backend %q (want %q or %q)", s, BackendFS, BackendGRPC)
	}
}

// New returns the RunStore for the selected backend. Only the filesystem
// backend is wired today; grpc returns a not-implemented error so the flag
// surface exists ahead of the transport landing.
func New(b Backend) (RunStore, error) {
	switch b {
	case BackendFS:
		return FS{}, nil
	case BackendGRPC:
		return nil, fmt.Errorf("runstore: %q backend not implemented yet", BackendGRPC)
	default:
		return nil, fmt.Errorf("runstore: unknown backend %q", b)
	}
}
