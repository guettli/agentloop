package runstore

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// Mirror keeps a second, durable copy of the run files the leader writes
// (agentloop#1516 C2: rundb, in Postgres). dir is the run directory relative to
// the data directory, with forward slashes.
type Mirror interface {
	// PutFile replaces the copy of dir/name with everything r yields.
	PutFile(dir, name string, r io.Reader) error
	// NewWriter starts a fresh copy of dir/name and returns a writer that
	// appends to it.
	NewWriter(dir, name string) (io.WriteCloser, error)
}

// Mirrored is the leader's RunStore when a Mirror is configured: every write
// goes to the files under base exactly as FS does, and is then copied to the
// mirror. Reads come from the files only; they are the working copy, and the
// mirror is what a leader on an empty volume restores them from.
//
// A mirror failure never fails the write: the file on the volume is intact and
// the run goes on. It is logged at error level, so a broken mirror shows up
// while the volume still holds everything.
type Mirrored struct {
	FS
	base string
	m    Mirror
}

var _ RunStore = Mirrored{}

// NewMirrored returns a RunStore writing the run files under base and copying
// every write to m.
func NewMirrored(base string, m Mirror) Mirrored {
	return Mirrored{base: filepath.Clean(base), m: m}
}

// key maps an absolute run directory onto the mirror's dir, or ok=false for a
// directory outside base (then the write is not mirrored).
func (s Mirrored) key(runDir string) (string, bool) {
	rel, err := filepath.Rel(s.base, filepath.Clean(runDir))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func (s Mirrored) logFailure(runDir, name string, err error) {
	slog.Error("run file not copied to the run database; only the volume has it",
		"component", "runstore", "run_dir", runDir, "file", name, "err", err)
}

// mirrorFile copies the file just written at runDir/name to the mirror.
func (s Mirrored) mirrorFile(runDir, name string) {
	dir, ok := s.key(runDir)
	if !ok {
		return
	}
	f, err := os.Open(filepath.Join(runDir, name))
	if err != nil {
		s.logFailure(runDir, name, err)
		return
	}
	defer func() { _ = f.Close() }()
	if err := s.m.PutFile(dir, name, f); err != nil {
		s.logFailure(runDir, name, err)
	}
}

// PutPrompt writes the prompt file and copies it to the mirror.
func (s Mirrored) PutPrompt(runDir, content string) (string, error) {
	p, err := s.FS.PutPrompt(runDir, content)
	if err == nil {
		s.mirrorFile(runDir, PromptFile)
	}
	return p, err
}

// PutConfig writes the acpx-config and copies it to the mirror.
func (s Mirrored) PutConfig(runDir string, data []byte) (string, error) {
	p, err := s.FS.PutConfig(runDir, data)
	if err == nil {
		s.mirrorFile(runDir, ConfigFile)
	}
	return p, err
}

// PutSessionSnapshot writes the snapshot file and then copies the complete
// file to the mirror, so the mirror never holds a half-received snapshot.
func (s Mirrored) PutSessionSnapshot(runDir string, r io.Reader) error {
	if err := s.FS.PutSessionSnapshot(runDir, r); err != nil {
		return err
	}
	s.mirrorFile(runDir, SessionSnapshotFile)
	return nil
}

// OutputWriter opens output.json and tees every write to the mirror.
func (s Mirrored) OutputWriter(runDir string) (io.WriteCloser, error) {
	w, err := s.FS.OutputWriter(runDir)
	if err != nil {
		return nil, err
	}
	return s.tee(runDir, OutputFile, w), nil
}

// StderrWriter opens stderr and tees every write to the mirror.
func (s Mirrored) StderrWriter(runDir string) (io.WriteCloser, error) {
	w, err := s.FS.StderrWriter(runDir)
	if err != nil {
		return nil, err
	}
	return s.tee(runDir, StderrFile, w), nil
}

func (s Mirrored) tee(runDir, name string, file io.WriteCloser) io.WriteCloser {
	t := &teeWriter{file: file, s: s, runDir: runDir, name: name}
	if dir, ok := s.key(runDir); ok {
		mw, err := s.m.NewWriter(dir, name)
		if err != nil {
			s.logFailure(runDir, name, err)
		} else {
			t.mirror = mw
		}
	}
	return t
}

// teeWriter writes to the file and, while it works, to the mirror. The first
// mirror error drops the mirror for the rest of the stream: its copy is then
// incomplete, which the error log says.
type teeWriter struct {
	file         io.WriteCloser
	mirror       io.WriteCloser
	s            Mirrored
	runDir, name string
}

func (t *teeWriter) Write(p []byte) (int, error) {
	n, err := t.file.Write(p)
	if err != nil {
		return n, err
	}
	if t.mirror != nil {
		if _, merr := t.mirror.Write(p); merr != nil {
			t.s.logFailure(t.runDir, t.name, merr)
			_ = t.mirror.Close()
			t.mirror = nil
		}
	}
	return n, nil
}

func (t *teeWriter) Close() error {
	err := t.file.Close()
	if t.mirror != nil {
		if merr := t.mirror.Close(); merr != nil {
			t.s.logFailure(t.runDir, t.name, merr)
		}
		t.mirror = nil
	}
	return err
}
