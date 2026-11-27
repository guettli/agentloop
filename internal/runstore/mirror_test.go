package runstore_test

import (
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

// memMirror is an in-memory Mirror that records what it was given.
type memMirror struct {
	mu    sync.Mutex
	files map[string][]byte
}

func (m *memMirror) PutFile(dir, name string, data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[dir+"/"+name] = data
}

func (m *memMirror) NewWriter(dir, name string) io.WriteCloser {
	m.mu.Lock()
	m.files[dir+"/"+name] = nil
	m.mu.Unlock()
	return &memWriter{m: m, key: dir + "/" + name}
}

func (m *memMirror) get(key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.files[key]
	return b, ok
}

type memWriter struct {
	m   *memMirror
	key string
}

func (w *memWriter) Write(p []byte) (int, error) {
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
	if err := s.PutModelUsage(runDir, []byte(`{"version":1}`)); err != nil {
		t.Fatal(err)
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
		rel + "/" + runstore.ModelUsageFile:                                `{"version":1}`,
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

func TestPutModelUsageReplacesWholeFile(t *testing.T) {
	_, runDir, _, s := setup(t)
	for _, data := range []string{"a longer first ledger", "short"} {
		if err := s.PutModelUsage(runDir, []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(filepath.Join(runDir, runstore.ModelUsageFile))
	if err != nil || string(got) != "short" {
		t.Fatalf("ledger = %q, %v; want %q", got, err, "short")
	}
	entries, err := os.ReadDir(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("run dir holds %d entries, want only the ledger (no temporary files left)", len(entries))
	}
}
