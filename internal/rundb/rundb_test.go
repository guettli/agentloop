package rundb

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const runDir = "loop/issues/7.meta/run-20261123T100000.000000000Z"

func put(t *testing.T, d *DB, dir, name, data string) {
	t.Helper()
	if _, err := d.putFile(context.Background(), dir, name, strings.NewReader(data), false, nil); err != nil {
		t.Fatal(err)
	}
}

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
			put(t, d, runDir, "prompt.md", string(tc.data))
			got, ok := d.readFile(t, runDir, "prompt.md")
			if !ok || !bytes.Equal(got, tc.data) {
				t.Fatalf("got %d bytes ok=%v, want %d bytes", len(got), ok, len(tc.data))
			}
		})
	}
	// A shorter copy after a longer one keeps none of the old chunks.
	put(t, d, runDir, "prompt.md", "short")
	if got, _ := d.readFile(t, runDir, "prompt.md"); string(got) != "short" {
		t.Fatalf("after shorter put: %q", got)
	}
	var stale int
	if err := d.pool.QueryRow(context.Background(), `SELECT count(*) FROM run_file WHERE dir = $1 AND name = 'prompt.md'`, runDir).Scan(&stale); err != nil || stale != 1 {
		t.Fatalf("rows of prompt.md: %d, %v; want 1", stale, err)
	}
	if _, ok := d.readFile(t, runDir, "output.json"); ok {
		t.Fatal("missing file reported as stored")
	}
}

func TestAsyncPutFile(t *testing.T) {
	d, _ := newTestDB(t)
	d.PutFile(runDir, "acpx-config", []byte("one"))
	d.PutFile(runDir, "acpx-config", []byte("two"))
	d.waitPending()
	if got, _ := d.readFile(t, runDir, "acpx-config"); string(got) != "two" {
		t.Fatalf("the newer copy must win, got %q", got)
	}
}

func newStream(t *testing.T, d *DB, name string) *streamWriter {
	t.Helper()
	return d.NewWriter(runDir, name).(*streamWriter)
}

func TestStreamRoundTripAndReplay(t *testing.T) {
	d, _ := newTestDB(t)
	w := newStream(t, d, "output.json")
	var want bytes.Buffer
	line := []byte(`{"jsonrpc":"2.0","method":"session/update"}` + "\n")
	for want.Len() < 3*flushBytes {
		_, _ = w.Write(line)
		want.Write(line)
	}
	_ = w.Close()
	w.wait()
	if got, _ := d.readFile(t, runDir, "output.json"); !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("stored %d bytes, want %d", len(got), want.Len())
	}
	if !d.complete(t, runDir, "output.json") {
		t.Fatal("a closed stream must be marked complete")
	}

	// A reconnecting worker reopens the stream and replays it: the new copy
	// replaces the old one.
	w2 := newStream(t, d, "output.json")
	_, _ = w2.Write([]byte("replayed"))
	_ = w2.Close()
	w2.wait()
	if got, _ := d.readFile(t, runDir, "output.json"); string(got) != "replayed" {
		t.Fatalf("after replay: %q", got)
	}
}

// headGen returns the committed head generation of dir/name (0 if none).
func headGen(t *testing.T, d *DB, dir, name string) int64 {
	t.Helper()
	var gen int64
	err := d.pool.QueryRow(context.Background(), `SELECT coalesce(max(gen), 0) FROM run_file_head WHERE dir = $1 AND name = $2`, dir, name).Scan(&gen)
	if err != nil {
		t.Fatal(err)
	}
	return gen
}

func waitHead(t *testing.T, d *DB, dir, name string, after int64) int64 {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if g := headGen(t, d, dir, name); g > after {
			return g
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no head for %s/%s", dir, name)
	return 0
}

// The old stream of a reconnect may still flush after the new one started
// (its head already committed); it must not touch the new copy.
func TestStaleStreamCannotCorruptNewerCopy(t *testing.T) {
	d, _ := newTestDB(t)
	old := newStream(t, d, "stderr")
	_, _ = old.Write([]byte("old start\n"))
	oldGen := waitHead(t, d, runDir, "stderr", 0)
	fresh := newStream(t, d, "stderr")
	waitHead(t, d, runDir, "stderr", oldGen)
	_, _ = fresh.Write([]byte("new copy\n"))
	_, _ = old.Write(bytes.Repeat([]byte("x"), 2*flushBytes)) // would flush now
	_ = old.Close()
	_ = fresh.Close()
	old.wait()
	fresh.wait()
	if got, _ := d.readFile(t, runDir, "stderr"); string(got) != "new copy\n" {
		t.Fatalf("got %d bytes, want the new copy", len(got))
	}
}

// With the pool exhausted, the older of two streams may reach the database
// after the newer one: the newer copy must still win (agentloop#1579 review 2).
func TestNewerStreamWinsWhenOlderStartsLate(t *testing.T) {
	d, _ := newTestDB(t)
	ctx := context.Background()
	for i := range 10 {
		var held []interface{ Release() }
		for range maxConns {
			c, err := d.pool.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			held = append(held, c)
		}
		old := newStream(t, d, "output.json")
		time.Sleep(5 * time.Millisecond)
		fresh := newStream(t, d, "output.json")
		want := fmt.Sprintf("fresh %d", i)
		_, _ = fresh.Write([]byte(want))
		_ = old.Close()
		_ = fresh.Close()
		for _, c := range held {
			c.Release()
		}
		old.wait()
		fresh.wait()
		if got, _ := d.readFile(t, runDir, "output.json"); string(got) != want {
			t.Fatalf("iteration %d: got %q, want %q", i, got, want)
		}
	}
}

func TestAbortedStreamStaysIncomplete(t *testing.T) {
	d, _ := newTestDB(t)
	w := newStream(t, d, "output.json")
	_, _ = w.Write([]byte("partial"))
	w.Abort()
	w.wait()
	if got, _ := d.readFile(t, runDir, "output.json"); string(got) != "partial" {
		t.Fatalf("got %q", got)
	}
	if d.complete(t, runDir, "output.json") {
		t.Fatal("an aborted stream must stay incomplete")
	}
}

// Close lets open streams store what they hold, marks them incomplete, and
// starts nothing new afterwards.
func TestCloseFlushesOpenStreams(t *testing.T) {
	d, dsn := newTestDB(t)
	w := newStream(t, d, "stderr")
	_, _ = w.Write([]byte("before shutdown"))
	d.Close()
	w.wait()
	d2, err := Open(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	if got, _ := d2.readFile(t, runDir, "stderr"); string(got) != "before shutdown" {
		t.Fatalf("got %q", got)
	}
	if d2.complete(t, runDir, "stderr") {
		t.Fatal("a stream cut by shutdown must stay incomplete")
	}
	// After Close nothing new is started, and nothing blocks or panics.
	d.PutFile(runDir, "prompt.md", []byte("late"))
	late := d.NewWriter(runDir, "acpx-config")
	_, _ = late.Write([]byte("late"))
	_ = late.Close()
}

func TestEmptyStreamIsAnEmptyFile(t *testing.T) {
	d, _ := newTestDB(t)
	w := newStream(t, d, "stderr")
	_ = w.Close()
	w.wait()
	if got, ok := d.readFile(t, runDir, "stderr"); !ok || len(got) != 0 {
		t.Fatalf("got %q ok=%v", got, ok)
	}
}

func TestStreamFlushesQuietTail(t *testing.T) {
	d, _ := newTestDB(t)
	w := newStream(t, d, "stderr")
	defer func() { _ = w.Close(); w.wait() }()
	_, _ = w.Write([]byte("slow line\n"))
	deadline := time.Now().Add(3 * flushInterval)
	for time.Now().Before(deadline) {
		if got, _ := d.readFile(t, runDir, "stderr"); string(got) == "slow line\n" {
			if d.complete(t, runDir, "stderr") {
				t.Fatal("an open stream must not be marked complete")
			}
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("a quiet stream's tail was not stored within the flush interval")
}

func TestInvalidKeys(t *testing.T) {
	d, _ := newTestDB(t)
	for _, k := range [][2]string{
		{"", "prompt.md"}, {".", "prompt.md"}, {"/abs/run-1", "prompt.md"}, {"../run-1", "prompt.md"},
		{"a/../../run-1", "prompt.md"}, {"loop/issues/7.meta", "prompt.md"},
		{runDir, ""}, {runDir, "../x"}, {runDir, "a/b"}, {runDir, "meta.json"},
	} {
		if _, err := d.putFile(context.Background(), k[0], k[1], strings.NewReader("x"), false, nil); err == nil {
			t.Errorf("putFile(%q, %q) accepted", k[0], k[1])
		}
		d.PutFile(k[0], k[1], []byte("x"))
		w := d.NewWriter(k[0], k[1])
		_, _ = w.Write([]byte("x"))
		_ = w.Close()
	}
	d.waitPending()
	var n int
	if err := d.pool.QueryRow(context.Background(), `SELECT count(*) FROM run_file_head`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("invalid keys stored %d heads (%v)", n, err)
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
	put(t, d, runDir, "prompt.md", "the prompt")
	put(t, d, runDir, "output.json", "stored output")
	put(t, d, snapDir, "session.tar.gz", "snapshot bytes")
	if _, err := d.pool.Exec(ctx, `UPDATE run_file_head SET complete = false WHERE name = 'session.tar.gz'`); err != nil {
		t.Fatal(err)
	}
	// A file already on the volume wins: it may be newer than the stored copy.
	local := filepath.Join(base, runDir, "output.json")
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(local, []byte("local output"), 0o644); err != nil {
		t.Fatal(err)
	}

	n, incomplete, err := d.RestoreMissing(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 || incomplete != 1 {
		t.Fatalf("restored %d (%d incomplete), want 2 (1)", n, incomplete)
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
	entries, _ := os.ReadDir(filepath.Join(base, runDir))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			t.Errorf("leftover temp file %s", e.Name())
		}
	}
	// With the marker written, a run pruned from the volume stays pruned.
	if err := os.RemoveAll(filepath.Join(base, runDir)); err != nil {
		t.Fatal(err)
	}
	if n, _, err := d.RestoreMissing(ctx, base); err != nil || n != 0 {
		t.Fatalf("restore on a marked volume: %d, %v", n, err)
	}
	if _, err := os.Stat(filepath.Join(base, runDir)); err == nil {
		t.Fatal("a pruned run dir was brought back")
	}
}

func TestBackfill(t *testing.T) {
	d, _ := newTestDB(t)
	ctx := context.Background()
	base := t.TempDir()
	start := time.Now()
	old := start.Add(-time.Minute)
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
	write("loop/issues/8.meta/run-20261123T110000.000000000Z/output.json", "this process wrote it", start.Add(time.Second))
	// Already stored (mirrored by a live writer): left as it is.
	write("loop/issues/9.meta/run-1/stderr", "disk copy", old)
	put(t, d, "loop/issues/9.meta/run-1", "stderr", "mirrored copy")

	n, err := d.Backfill(ctx, base, start)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("backfilled %d files, want 2", n)
	}
	if got, _ := d.readFile(t, runDir, "output.json"); string(got) != "old output" {
		t.Errorf("output.json: %q", got)
	}
	if _, ok := d.readFile(t, "loop/issues/8.meta/run-20261123T110000.000000000Z", "output.json"); ok {
		t.Error("a file written after the process start must be left to the mirror")
	}
	if got, _ := d.readFile(t, "loop/issues/9.meta/run-1", "stderr"); string(got) != "mirrored copy" {
		t.Errorf("stored copy overwritten: %q", got)
	}
	// The marker makes later calls a no-op.
	write("loop/issues/10.meta/run-2/output.json", "after the backfill", old)
	if n, err := d.Backfill(ctx, base, start); err != nil || n != 0 {
		t.Fatalf("second backfill: %d, %v", n, err)
	}
}

func TestPruneDeleted(t *testing.T) {
	d, _ := newTestDB(t)
	ctx := context.Background()
	base := t.TempDir()
	if _, err := d.PruneDeleted(ctx, base); err == nil {
		t.Fatal("prune without the restored marker must refuse")
	}
	if err := os.WriteFile(filepath.Join(base, RestoredMarker), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	keep := "loop/issues/1.meta/run-1"
	gone := "loop/issues/2.meta/run-2"
	recent := "loop/issues/3.meta/run-3"
	for _, dir := range []string{keep, gone, recent} {
		put(t, d, dir, "prompt.md", "p")
	}
	if err := os.MkdirAll(filepath.Join(base, keep), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := d.pool.Exec(ctx, `UPDATE run_file_head SET updated_at = now() - interval '2 hours' WHERE dir <> $1`, recent); err != nil {
		t.Fatal(err)
	}
	n, err := d.PruneDeleted(ctx, base)
	if err != nil || n != 1 {
		t.Fatalf("pruned %d, %v; want 1", n, err)
	}
	if _, ok := d.readFile(t, gone, "prompt.md"); ok {
		t.Error("the pruned dir is still stored")
	}
	for _, dir := range []string{keep, recent} {
		if _, ok := d.readFile(t, dir, "prompt.md"); !ok {
			t.Errorf("%s was dropped", dir)
		}
	}

	// A volume missing most of its run dirs was lost, not pruned.
	for i := range pruneMinRefuse {
		put(t, d, fmt.Sprintf("loop/issues/%d.meta/run-x", 100+i), "prompt.md", "p")
	}
	if _, err := d.pool.Exec(ctx, `UPDATE run_file_head SET updated_at = now() - interval '2 hours'`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.PruneDeleted(ctx, base); err == nil {
		t.Fatal("prune must refuse when most stored dirs are missing")
	}
	if _, ok := d.readFile(t, "loop/issues/100.meta/run-x", "prompt.md"); !ok {
		t.Fatal("a refused prune dropped copies")
	}
}

var _ io.WriteCloser = (*streamWriter)(nil)

// After a start without the database, the next Backfill runs again although
// its one-time pass is done, and clears the marker.
func TestBackfillCatchesUpAfterUnmirroredStart(t *testing.T) {
	d, _ := newTestDB(t)
	ctx := context.Background()
	base := t.TempDir()
	if _, err := d.Backfill(ctx, base, time.Now()); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(base, runDir, "output.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("written while unmirrored"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := MarkUnmirrored(base); err != nil {
		t.Fatal(err)
	}
	n, err := d.Backfill(ctx, base, time.Now().Add(time.Second))
	if err != nil || n != 1 {
		t.Fatalf("catch-up backfill: %d, %v; want 1", n, err)
	}
	if _, err := os.Stat(filepath.Join(base, UnmirroredMarker)); err == nil {
		t.Fatal("the unmirrored marker must be removed after the catch-up")
	}
}

func TestPruneDropsRemovedLoopsAndOrphans(t *testing.T) {
	d, _ := newTestDB(t)
	ctx := context.Background()
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, RestoredMarker), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A whole loop removed: more than the guard allows, but deliberate.
	for i := range pruneMinRefuse + 5 {
		put(t, d, fmt.Sprintf("gone-loop/issues/%d.meta/run-x", i), "prompt.md", "p")
	}
	put(t, d, runDir, "prompt.md", "kept")
	if err := os.MkdirAll(filepath.Join(base, runDir), 0o755); err != nil {
		t.Fatal(err)
	}
	// An orphaned chunk of a generation that is no head.
	if _, err := d.pool.Exec(ctx, `INSERT INTO run_file (dir, name, gen, seq, data) VALUES ($1, 'prompt.md', 999999, 5, 'stale')`, runDir); err != nil {
		t.Fatal(err)
	}
	if _, err := d.pool.Exec(ctx, `UPDATE run_file_head SET updated_at = now() - interval '2 hours'`); err != nil {
		t.Fatal(err)
	}
	n, err := d.PruneDeleted(ctx, base)
	if err != nil || n != pruneMinRefuse+5 {
		t.Fatalf("pruned %d, %v; want %d", n, err, pruneMinRefuse+5)
	}
	var orphans int
	if err := d.pool.QueryRow(ctx, `SELECT count(*) FROM run_file WHERE gen = 999999`).Scan(&orphans); err != nil || orphans != 0 {
		t.Fatalf("orphaned chunks left: %d, %v", orphans, err)
	}
	if got, _ := d.readFile(t, runDir, "prompt.md"); string(got) != "kept" {
		t.Fatalf("kept dir: %q", got)
	}
}

func TestHasRunTrees(t *testing.T) {
	base := t.TempDir()
	if has, err := HasRunTrees(base); err != nil || has {
		t.Fatalf("empty dir: %v, %v", has, err)
	}
	if err := os.MkdirAll(filepath.Join(base, "loop", "issues"), 0o755); err != nil {
		t.Fatal(err)
	}
	if has, err := HasRunTrees(base); err != nil || !has {
		t.Fatalf("with a run tree: %v, %v", has, err)
	}
}

// A wiped volume whose marker survived (rm -rf /data/* skips dotfiles) must
// not prune every copy away (agentloop#1579 review 3).
func TestPruneRefusesWhenAllLoopsAreGone(t *testing.T) {
	d, _ := newTestDB(t)
	ctx := context.Background()
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, RestoredMarker), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, loop := range []string{"a", "b", "c"} {
		for i := range 3 {
			put(t, d, fmt.Sprintf("%s/issues/%d.meta/run-x", loop, i), "prompt.md", "p")
		}
	}
	if _, err := d.pool.Exec(ctx, `UPDATE run_file_head SET updated_at = now() - interval '2 hours'`); err != nil {
		t.Fatal(err)
	}
	if n, err := d.PruneDeleted(ctx, base); err != nil || n != 0 {
		t.Fatalf("with every loop tree missing nothing may be dropped: %d, %v", n, err)
	}
	// One of three loops removed is fine.
	for _, loop := range []string{"b", "c"} {
		if err := os.MkdirAll(filepath.Join(base, loop), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	n, err := d.PruneDeleted(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	// Loop a's 3 dirs go; b's and c's dirs are missing too (only the loop
	// roots exist), 6 of 9, which stays under pruneMinRefuse.
	if n != 9 {
		t.Fatalf("pruned %d, want 9", n)
	}
}

// A stream closed normally just before shutdown is still marked complete.
func TestStreamClosedAtShutdownIsComplete(t *testing.T) {
	for i := range 10 {
		d, dsn := newTestDB(t)
		w := newStream(t, d, "output.json")
		_, _ = w.Write([]byte("done"))
		_ = w.Close()
		d.Close()
		w.wait()
		d2, err := Open(context.Background(), dsn)
		if err != nil {
			t.Fatal(err)
		}
		if !d2.complete(t, runDir, "output.json") {
			t.Fatalf("iteration %d: a closed stream must be complete", i)
		}
		d2.Close()
	}
}

func TestMissedWritesAfterClose(t *testing.T) {
	d, _ := newTestDB(t)
	d.Close()
	if d.MissedWrites() {
		t.Fatal("nothing was missed yet")
	}
	d.PutFile(runDir, "prompt.md", []byte("late"))
	if !d.MissedWrites() {
		t.Fatal("a write after Close must be reported")
	}
}

func TestOpenStreamAtShutdownIsMissed(t *testing.T) {
	d, _ := newTestDB(t)
	w := newStream(t, d, "stderr")
	_, _ = w.Write([]byte("still running"))
	waitHead(t, d, runDir, "stderr", 0)
	d.Close()
	w.wait()
	if !d.MissedWrites() {
		t.Fatal("a stream still open at shutdown must be reported")
	}
}

// Catching up, a snapshot rewritten while the database was unreachable
// replaces the older stored copy.
func TestCatchUpReplacesOlderCopy(t *testing.T) {
	d, _ := newTestDB(t)
	ctx := context.Background()
	base := t.TempDir()
	snapDir := "loop/issues/7.meta/run-sess-abc"
	put(t, d, snapDir, "session.tar.gz", "old snapshot")
	if _, err := d.pool.Exec(ctx, `UPDATE run_file_head SET updated_at = now() - interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(base, snapDir, "session.tar.gz")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("new snapshot"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Backfill(ctx, base, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	// Not catching up: the stored copy is kept.
	if got, _ := d.readFile(t, snapDir, "session.tar.gz"); string(got) != "old snapshot" {
		t.Fatalf("plain backfill replaced a copy: %q", got)
	}
	if err := MarkUnmirrored(base); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Backfill(ctx, base, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if got, _ := d.readFile(t, snapDir, "session.tar.gz"); string(got) != "new snapshot" {
		t.Fatalf("catch-up kept the stale copy: %q", got)
	}
}
