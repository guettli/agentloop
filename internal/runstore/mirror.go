package runstore

import (
	"bytes"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
)

// Mirror keeps a second, durable copy of the run files the leader writes
// (agentloop#1516 C2: rundb, in Postgres). dir is the run directory relative to
// the data directory, with forward slashes.
//
// Both methods must return at once and never fail the caller: the copy is
// made in the background, and a mirror that cannot keep up gives the copy up
// and logs it. That is what keeps a slow database out of a worker's RPC.
type Mirror interface {
	// PutFile stores data as the new copy of dir/name.
	PutFile(dir, name string, data []byte)
	// NewWriter starts a new copy of dir/name and returns a writer appending
	// to it. Its Write and Close do not block and do not fail.
	NewWriter(dir, name string) io.WriteCloser
}

// Mirrored is the leader's RunStore when a Mirror is configured: every write
// goes to the files under base exactly as FS does, and is also handed to the
// mirror. Reads come from the files only; they are the working copy, and the
// mirror is what a leader on an empty volume restores them from.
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

// PutPrompt writes the prompt file and copies it to the mirror.
func (s Mirrored) PutPrompt(runDir, content string) (string, error) {
	p, err := s.FS.PutPrompt(runDir, content)
	if err != nil {
		return p, err
	}
	if dir, ok := s.key(runDir); ok {
		s.m.PutFile(dir, PromptFile, []byte(content))
	}
	return p, nil
}

// PutConfig writes the acpx-config and copies it to the mirror.
func (s Mirrored) PutConfig(runDir string, data []byte) (string, error) {
	p, err := s.FS.PutConfig(runDir, data)
	if err != nil {
		return p, err
	}
	if dir, ok := s.key(runDir); ok {
		s.m.PutFile(dir, ConfigFile, bytes.Clone(data))
	}
	return p, nil
}

// PutModelUsage writes the model-usage ledger and copies it to the mirror.
func (s Mirrored) PutModelUsage(runDir string, data []byte) error {
	if err := s.FS.PutModelUsage(runDir, data); err != nil {
		return err
	}
	if dir, ok := s.key(runDir); ok {
		s.m.PutFile(dir, ModelUsageFile, bytes.Clone(data))
	}
	return nil
}

// MirrorMaxPutBytes bounds a file Mirrored holds in memory for the mirror (a
// session snapshot); a larger one stays on the volume only.
const MirrorMaxPutBytes = 256 << 20

// PutSessionSnapshot writes the snapshot file and copies exactly the bytes it
// wrote to the mirror, only once the whole snapshot arrived: the mirror never
// gets half a snapshot, nor one a concurrent push rewrote on disk meanwhile.
func (s Mirrored) PutSessionSnapshot(runDir string, r io.Reader) error {
	dir, ok := s.key(runDir)
	if !ok {
		return s.FS.PutSessionSnapshot(runDir, r)
	}
	buf := &cappedBuffer{limit: MirrorMaxPutBytes}
	if err := s.FS.PutSessionSnapshot(runDir, io.TeeReader(r, buf)); err != nil {
		return err
	}
	if buf.over {
		slog.Error("session snapshot too large for the run database; only the volume has it",
			"component", "runstore", "run_dir", runDir, "limit_bytes", MirrorMaxPutBytes)
		return nil
	}
	s.m.PutFile(dir, SessionSnapshotFile, buf.b)
	return nil
}

// cappedBuffer collects writes up to limit bytes; past it, it drops what it
// holds and remembers that it was over.
type cappedBuffer struct {
	b     []byte
	limit int
	over  bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.over {
		return len(p), nil
	}
	if len(c.b)+len(p) > c.limit {
		c.over, c.b = true, nil
		return len(p), nil
	}
	c.b = append(c.b, p...)
	return len(p), nil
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
	dir, ok := s.key(runDir)
	if !ok {
		return file
	}
	return &teeWriter{file: file, mirror: s.m.NewWriter(dir, name)}
}

// teeWriter writes to the file, then hands the same bytes to the mirror, whose
// Write neither blocks nor fails.
type teeWriter struct {
	file   io.WriteCloser
	mirror io.WriteCloser
}

func (t *teeWriter) Write(p []byte) (int, error) {
	n, err := t.file.Write(p)
	if n > 0 {
		_, _ = t.mirror.Write(p[:n])
	}
	return n, err
}

func (t *teeWriter) Close() error {
	_ = t.mirror.Close()
	return t.file.Close()
}

// Abort ends a stream that broke off: the mirror keeps its copy marked
// incomplete (when it can tell), the file is closed as usual.
func (t *teeWriter) Abort() {
	if a, ok := t.mirror.(interface{ Abort() }); ok {
		a.Abort()
	} else {
		_ = t.mirror.Close()
	}
	_ = t.file.Close()
}
