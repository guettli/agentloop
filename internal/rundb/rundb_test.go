package rundb

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const runDir = "loop/issues/7.meta/run-20261123T100000.000000000Z"

func TestPutFileRoundTrip(t *testing.T) {
	d, _ := newTestDB(t)
	big := bytes.Repeat([]byte("0123456789abcdef"), (2*chunkBytes+123)/16+1) // three chunks
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"small", []byte("hello")},
		{"multi-chunk", big},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := d.PutFile(runDir, "prompt.md", bytes.NewReader(tc.data)); err != nil {
				t.Fatal(err)
			}
			got, ok := d.readFile(t, runDir, "prompt.md")
			if !ok || !bytes.Equal(got, tc.data) {
				t.Fatalf("got %d bytes ok=%v, want %d bytes", len(got), ok, len(tc.data))
			}
		})
	}
	// A shorter Put after a longer one must not keep the old tail chunks.
	if err := d.PutFile(runDir, "prompt.md", strings.NewReader("short")); err != nil {
		t.Fatal(err)
	}
	if got, _ := d.readFile(t, runDir, "prompt.md"); string(got) != "short" {
		t.Fatalf("after shorter put: %q", got)
	}
	if _, ok := d.readFile(t, runDir, "missing"); ok {
		t.Fatal("missing file reported as stored")
	}
}

func TestWriterStreamsAndTruncates(t *testing.T) {
	d, _ := newTestDB(t)
	w, err := d.NewWriter(runDir, "output.json")
	if err != nil {
		t.Fatal(err)
	}
	// Opening alone already stores an empty file, like os.Create.
	if got, ok := d.readFile(t, runDir, "output.json"); !ok || len(got) != 0 {
		t.Fatalf("after open: %q ok=%v", got, ok)
	}
	var want bytes.Buffer
	line := []byte(`{"jsonrpc":"2.0","method":"session/update"}` + "\n")
	for want.Len() < 3*flushBytes {
		if _, err := w.Write(line); err != nil {
			t.Fatal(err)
		}
		want.Write(line)
	}
	// Past flushBytes, most of the stream is stored before Close.
	if got, _ := d.readFile(t, runDir, "output.json"); len(got) < 2*flushBytes || !bytes.HasPrefix(want.Bytes(), got) {
		t.Fatalf("before close: %d bytes stored, want a prefix of at least %d", len(got), 2*flushBytes)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if got, _ := d.readFile(t, runDir, "output.json"); !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("after close: %d bytes, want %d", len(got), want.Len())
	}

	// A reconnecting worker reopens the stream and replays it: the new copy
	// replaces the old one instead of appending to it.
	w2, err := d.NewWriter(runDir, "output.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w2.Write([]byte("replayed")); err != nil {
		t.Fatal(err)
	}
	if err := w2.Close(); err != nil {
		t.Fatal(err)
	}
	if got, _ := d.readFile(t, runDir, "output.json"); string(got) != "replayed" {
		t.Fatalf("after replay: %q", got)
	}
}

func TestWriterFlushesAfterInterval(t *testing.T) {
	d, _ := newTestDB(t)
	w, err := d.NewWriter(runDir, "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	ww := w.(*writer)
	ww.lastFlush = time.Now().Add(-2 * flushInterval)
	if _, err := w.Write([]byte("slow line\n")); err != nil {
		t.Fatal(err)
	}
	if got, _ := d.readFile(t, runDir, "stderr"); string(got) != "slow line\n" {
		t.Fatalf("a write after flushInterval must be stored at once, got %q", got)
	}
}

func TestInvalidKeys(t *testing.T) {
	d, _ := newTestDB(t)
	for _, k := range []FileKey{
		{"", "prompt.md"}, {"/abs/run-1", "prompt.md"}, {"../run-1", "prompt.md"}, {"a/../../run-1", "prompt.md"},
		{runDir, ""}, {runDir, "../x"}, {runDir, "a/b"}, {runDir, ".."},
	} {
		if err := d.PutFile(k.Dir, k.Name, strings.NewReader("x")); err == nil {
			t.Errorf("PutFile(%q, %q) accepted", k.Dir, k.Name)
		}
		if _, err := d.NewWriter(k.Dir, k.Name); err == nil {
			t.Errorf("NewWriter(%q, %q) accepted", k.Dir, k.Name)
		}
	}
}

func TestMigrateIsIdempotentAndRefusesNewerSchema(t *testing.T) {
	d, dsn := newTestDB(t)
	ctx := context.Background()
	d2, err := Open(ctx, dsn)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	d2.Close()
	if _, err := d.pool.Exec(ctx, `INSERT INTO rundb_schema (version) VALUES (999)`); err != nil {
		t.Fatal(err)
	}
	if d3, err := Open(ctx, dsn); err == nil {
		d3.Close()
		t.Fatal("Open accepted a database with a newer schema")
	}
}

func TestRestoreMissing(t *testing.T) {
	d, _ := newTestDB(t)
	ctx := context.Background()
	base := t.TempDir()
	snapDir := "loop/issues/7.meta/run-sess-abc"
	for _, f := range []struct{ dir, name, data string }{
		{runDir, "prompt.md", "the prompt"},
		{runDir, "output.json", "stored output"},
		{snapDir, "session.tar.gz", "snapshot bytes"},
	} {
		if err := d.PutFile(f.dir, f.name, strings.NewReader(f.data)); err != nil {
			t.Fatal(err)
		}
	}
	// A file already on the volume wins: it may be newer than the stored copy.
	local := filepath.Join(base, runDir, "output.json")
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(local, []byte("local output"), 0o644); err != nil {
		t.Fatal(err)
	}

	n, err := d.RestoreMissing(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("restored %d files, want 2", n)
	}
	for p, want := range map[string]string{
		filepath.Join(base, runDir, "prompt.md"): "the prompt",
		local:                                    "local output",
		filepath.Join(base, snapDir, "session.tar.gz"): "snapshot bytes",
	} {
		got, err := os.ReadFile(p)
		if err != nil || string(got) != want {
			t.Errorf("%s: %q, %v; want %q", p, got, err, want)
		}
	}
	// No temp files left behind, and a second run restores nothing.
	entries, _ := os.ReadDir(filepath.Join(base, runDir))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			t.Errorf("leftover temp file %s", e.Name())
		}
	}
	if n, err := d.RestoreMissing(ctx, base); err != nil || n != 0 {
		t.Fatalf("second restore: %d, %v", n, err)
	}
}

func TestBackfill(t *testing.T) {
	d, _ := newTestDB(t)
	ctx := context.Background()
	base := t.TempDir()
	old := time.Now().Add(-2 * backfillQuietPeriod)
	write := func(rel, data string, mtime time.Time) {
		t.Helper()
		p := filepath.Join(base, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	write(runDir+"/output.json", "old output", old)
	write(runDir+"/prompt.md", "old prompt", old)
	write(runDir+"/run-stats.json", "not a RunStore file", old)
	write("loop/issues/7.meta/timeline.json", "not in a run dir", old)
	write("loop/issues/8.meta/run-20261123T110000.000000000Z/output.json", "live stream", time.Now())
	// Already stored (e.g. mirrored since the deploy): left as it is.
	write("loop/issues/9.meta/run-1/stderr", "disk copy", old)
	if err := d.PutFile("loop/issues/9.meta/run-1", "stderr", strings.NewReader("mirrored copy")); err != nil {
		t.Fatal(err)
	}

	n, err := d.Backfill(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("backfilled %d files, want 2", n)
	}
	if got, _ := d.readFile(t, runDir, "output.json"); string(got) != "old output" {
		t.Errorf("output.json: %q", got)
	}
	if _, ok := d.readFile(t, runDir, "run-stats.json"); ok {
		t.Error("run-stats.json is not a RunStore file and must not be copied")
	}
	if _, ok := d.readFile(t, "loop/issues/8.meta/run-20261123T110000.000000000Z", "output.json"); ok {
		t.Error("a recently written file must be left to its own writer")
	}
	if got, _ := d.readFile(t, "loop/issues/9.meta/run-1", "stderr"); string(got) != "mirrored copy" {
		t.Errorf("stored copy overwritten: %q", got)
	}

	// The marker makes later calls a no-op.
	write("loop/issues/10.meta/run-2/output.json", "after the backfill", old)
	if n, err := d.Backfill(ctx, base); err != nil || n != 0 {
		t.Fatalf("second backfill: %d, %v", n, err)
	}
}

// Writer must satisfy io.WriteCloser through NewWriter's return type.
var _ io.WriteCloser = (*writer)(nil)
