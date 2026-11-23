package runstore_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/guettli/agentloop/internal/runstore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

// memMirror is an in-memory Mirror. failWrites makes every stream write fail
// after the first one, failPut every PutFile.
type memMirror struct {
	mu         sync.Mutex
	files      map[string][]byte
	failPut    bool
	failWrites bool
}

func (m *memMirror) PutFile(dir, name string, r io.Reader) error {
	if m.failPut {
		return errors.New("mirror down")
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[dir+"/"+name] = b
	return nil
}

func (m *memMirror) NewWriter(dir, name string) (io.WriteCloser, error) {
	m.mu.Lock()
	m.files[dir+"/"+name] = nil
	m.mu.Unlock()
	return &memWriter{m: m, key: dir + "/" + name}, nil
}

func (m *memMirror) get(key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.files[key]
	return b, ok
}

type memWriter struct {
	m      *memMirror
	key    string
	writes int
}

func (w *memWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.m.failWrites && w.writes > 1 {
		return 0, errors.New("mirror down")
	}
	w.m.mu.Lock()
	defer w.m.mu.Unlock()
	w.m.files[w.key] = append(w.m.files[w.key], p...)
	return len(p), nil
}

func (w *memWriter) Close() error { return nil }

const rel = "loop/issues/7.meta/run-20261123T100000.000000000Z"

func setup(t *testing.T) (string, string, *memMirror, runstore.Mirrored) {
	t.Helper()
	base := t.TempDir()
	runDir := filepath.Join(base, filepath.FromSlash(rel))
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	m := &memMirror{files: map[string][]byte{}}
	return base, runDir, m, runstore.NewMirrored(base, m)
}

func TestMirroredCopiesEveryWrite(t *testing.T) {
	base, runDir, m, s := setup(t)
	if _, err := s.PutPrompt(runDir, "the prompt"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutConfig(runDir, []byte("cfg")); err != nil {
		t.Fatal(err)
	}
	for _, open := range []func(string) (io.WriteCloser, error){s.OutputWriter, s.StderrWriter} {
		w, err := open(runDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, part := range []string{"a", "b", "c"} {
			if _, err := w.Write([]byte(part)); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	snapDir := runstore.SessionSnapshotKeyDir(runDir, "sess")
	if err := s.PutSessionSnapshot(snapDir, strings.NewReader("snapshot")); err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		rel + "/" + runstore.PromptFile:                                    "the prompt",
		rel + "/" + runstore.ConfigFile:                                    "cfg",
		rel + "/" + runstore.OutputFile:                                    "abc",
		rel + "/" + runstore.StderrFile:                                    "abc",
		"loop/issues/7.meta/run-sess-sess/" + runstore.SessionSnapshotFile: "snapshot",
	}
	for key, data := range want {
		got, ok := m.get(key)
		if !ok || string(got) != data {
			t.Errorf("mirror %s = %q (ok=%v), want %q", key, got, ok, data)
		}
		// The file on the volume is written exactly as FS writes it.
		disk, err := os.ReadFile(filepath.Join(base, filepath.FromSlash(key)))
		if err != nil || string(disk) != data {
			t.Errorf("file %s = %q, %v; want %q", key, disk, err, data)
		}
	}
}

func TestMirroredFailureNeverFailsTheWrite(t *testing.T) {
	_, runDir, m, s := setup(t)
	m.failPut = true
	m.failWrites = true
	if _, err := s.PutPrompt(runDir, "p"); err != nil {
		t.Fatalf("PutPrompt failed because the mirror did: %v", err)
	}
	w, err := s.OutputWriter(runDir)
	if err != nil {
		t.Fatal(err)
	}
	var want bytes.Buffer
	for i := range 5 {
		if _, err := w.Write([]byte("line\n")); err != nil {
			t.Fatalf("write %d failed because the mirror did: %v", i, err)
		}
		want.WriteString("line\n")
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	disk, _ := os.ReadFile(filepath.Join(runDir, runstore.OutputFile))
	if !bytes.Equal(disk, want.Bytes()) {
		t.Fatalf("file %q, want %q", disk, want.Bytes())
	}
	// The mirror got the first write only, then was dropped for the stream.
	if got, _ := m.get(rel + "/" + runstore.OutputFile); string(got) != "line\n" {
		t.Fatalf("mirror after failure: %q", got)
	}
}

func TestMirroredSkipsDirsOutsideBase(t *testing.T) {
	_, _, m, s := setup(t)
	outside := t.TempDir()
	if _, err := s.PutPrompt(outside, "p"); err != nil {
		t.Fatal(err)
	}
	if len(m.files) != 0 {
		t.Fatalf("a run dir outside base was mirrored: %v", m.files)
	}
}

// A failed snapshot write leaves nothing in the mirror.
func TestMirroredSnapshotOnlyWhenComplete(t *testing.T) {
	_, runDir, m, s := setup(t)
	snapDir := runstore.SessionSnapshotKeyDir(runDir, "sess")
	err := s.PutSessionSnapshot(snapDir, io.MultiReader(strings.NewReader("part"), errReader{}))
	if err == nil {
		t.Fatal("want the read error")
	}
	if len(m.files) != 0 {
		t.Fatalf("half a snapshot reached the mirror: %v", m.files)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("stream broke") }

// Mirrored behaves exactly like FS for every RunStore operation.
func TestMirroredConformance(t *testing.T) {
	base := t.TempDir()
	m := &memMirror{files: map[string][]byte{}}
	s := runstore.NewMirrored(base, m)
	var n atomic.Int64
	runConformance(t, func(t *testing.T) (runstore.RunStore, string) {
		dir := filepath.Join(base, "demo", "issues", "1.meta", "run-"+strconv.FormatInt(n.Add(1), 10))
		if err := os.MkdirAll(dir, 0o755); err != nil { // as meta.Store.CreateRun does
			t.Fatal(err)
		}
		return s, dir
	})
}

// The gRPC server writes a worker's bytes through the store WithStore sets.
func TestServerWritesThroughStore(t *testing.T) {
	base := t.TempDir()
	m := &memMirror{files: map[string][]byte{}}
	lis := bufconn.Listen(1 << 20)
	go func() {
		_ = runstore.Serve(lis, base, base, runstore.WithoutAuth(), runstore.WithStore(runstore.NewMirrored(base, m)))
	}()
	t.Cleanup(func() { _ = lis.Close() })
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := runstore.NewGRPCClient(conn)

	runDir := filepath.Join(base, filepath.FromSlash(rel))
	w, err := client.OutputWriter(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(`{"done":true}`)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if got, _ := m.get(rel + "/" + runstore.OutputFile); string(got) != `{"done":true}` {
		t.Fatalf("mirror got %q", got)
	}
}
