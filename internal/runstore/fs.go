package runstore

import (
	"errors"
	"io"
	"os"
	"path/filepath"
)

// FS is the leader-side on-disk RunStore: every method reads or writes a file
// inside the given run directory on the leader's PVC. The gRPC Server delegates
// its handlers to an FS so a PV-free worker's calls land on exactly the files
// the leader's own access sees. It is stateless, so the zero value is ready to
// use.
type FS struct{}

var _ RunStore = FS{}

// PutPrompt writes content to runDir/PromptFile with 0o644 and returns its path.
func (FS) PutPrompt(runDir, content string) (string, error) {
	path := filepath.Join(runDir, PromptFile)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// PutConfig writes data to runDir/ConfigFile with 0o644 and returns its path.
func (FS) PutConfig(runDir string, data []byte) (string, error) {
	path := filepath.Join(runDir, ConfigFile)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// GetPrompt reads runDir/PromptFile.
func (FS) GetPrompt(runDir string) ([]byte, error) {
	return os.ReadFile(filepath.Join(runDir, PromptFile))
}

// GetConfig reads runDir/ConfigFile.
func (FS) GetConfig(runDir string) ([]byte, error) {
	return os.ReadFile(filepath.Join(runDir, ConfigFile))
}

// OutputWriter creates runDir/OutputFile for writing, truncating any existing
// file, matching agent.Run's os.Create.
func (FS) OutputWriter(runDir string) (io.WriteCloser, error) {
	return os.Create(filepath.Join(runDir, OutputFile))
}

// StderrWriter creates runDir/StderrFile for writing, truncating any existing
// file, matching agent.Run's os.Create.
func (FS) StderrWriter(runDir string) (io.WriteCloser, error) {
	return os.Create(filepath.Join(runDir, StderrFile))
}

// GetOutput reads runDir/OutputFile.
func (FS) GetOutput(runDir string) ([]byte, error) {
	return os.ReadFile(filepath.Join(runDir, OutputFile))
}

// PutSessionSnapshot writes the tar-gzipped session store to
// runDir/SessionSnapshotFile. It creates runDir first: an environment snapshot
// is keyed by a per-session dir (run-sess-<session>) that CreateRun never makes,
// mirroring the gRPC server's ensureDir so both backends behave identically
// (issue #1200).
func (FS) PutSessionSnapshot(runDir string, r io.Reader) error {
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return err
	}
	f, err := os.Create(filepath.Join(runDir, SessionSnapshotFile))
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// PutModelUsage replaces runDir/ModelUsageFile with data. It writes a
// temporary file and renames it, so a reader never sees half a ledger.
func (FS) PutModelUsage(runDir string, data []byte) error {
	tmp, err := os.CreateTemp(runDir, ModelUsageFile+".tmp-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	// Synced before the rename, so a crash cannot leave a renamed but empty
	// ledger.
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(runDir, ModelUsageFile)); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	d, err := os.Open(runDir)
	if err != nil {
		return err
	}
	err = d.Sync()
	return errors.Join(err, d.Close())
}

// GetSessionSnapshot opens runDir/SessionSnapshotFile. The caller closes the
// returned reader.
func (FS) GetSessionSnapshot(runDir string) (io.ReadCloser, error) {
	return os.Open(filepath.Join(runDir, SessionSnapshotFile))
}
