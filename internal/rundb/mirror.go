package rundb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/guettli/agentloop/internal/runstore"
)

// The mirror side: DB implements runstore.Mirror. Neither PutFile nor a
// stream's Write ever waits for the database; the bytes go to a goroutine that
// stores them, so a slow or unreachable database cannot stall a worker's RPC
// or the agent behind it. A copy the mirror cannot keep up with is given up
// (its head stays incomplete) and the failure is logged.

// Stream flushing: a buffered stream becomes a chunk row at flushBytes, or at
// the next flushInterval tick (so a quiet stream's tail does not sit in
// memory). Bigger chunks compress better.
const (
	flushBytes    = 256 << 10
	flushInterval = 2 * time.Second
)

// streamQueueBytes bounds what one stream may hold waiting for the database
// before the mirror gives the copy up.
const streamQueueBytes = 16 << 20

// closeWait bounds how long Close waits for the background copies to finish
// their last flush, and then for the pool to close.
const closeWait = 5 * time.Second

// claim records that a new copy of key was started and returns its token, or
// ok=false once the DB is closing (then nothing more is started). Only the
// newest claim may make its copy the head: the check runs inside the
// transaction after the head row is locked (see setHeadIfLatest), so an older
// writer can never replace a newer one. It is per process, which is enough:
// one leader writes.
func (d *DB) claim(key string) (tok uint64, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.isClosing {
		d.missed = true
		return 0, false
	}
	d.counter++
	d.latest[key] = d.counter
	d.wg.Add(1)
	return d.counter, true
}

func (d *DB) isLatest(key string, tok uint64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.latest[key] == tok
}

// release ends a claim's background work.
func (d *DB) release(key string, tok uint64) {
	d.mu.Lock()
	if d.latest[key] == tok {
		delete(d.latest, key)
	}
	d.mu.Unlock()
	d.wg.Done()
}

var errSuperseded = errors.New("a newer copy was started")

// setHeadIfLatest makes gen the head of dir/name inside tx, then confirms the
// claim is still the newest. The upsert holds the head row lock until commit,
// so a newer writer's setHead waits for this transaction and then overwrites
// it; an older writer that finds itself superseded here rolls back.
func (d *DB) setHeadIfLatest(ctx context.Context, tx execer, dir, name string, gen int64, complete bool, latest func() bool) error {
	if err := setHead(ctx, tx, dir, name, gen, complete); err != nil {
		return err
	}
	if latest != nil && !latest() {
		return errSuperseded
	}
	return nil
}

// PutFile stores data as the new copy of dir/name in the background.
func (d *DB) PutFile(dir, name string, data []byte) {
	if err := validKey(dir, name); err != nil {
		logger().Error("run file not copied to the run database", "dir", dir, "file", name, "err", err)
		return
	}
	if len(data) > runstore.MirrorMaxPutBytes {
		logger().Error("run file too large to copy to the run database", "dir", dir, "file", name, "bytes", len(data))
		return
	}
	key := dir + "/" + name
	tok, ok := d.claim(key)
	if !ok {
		return
	}
	go func() {
		defer d.release(key, tok)
		_, err := d.putFile(d.ctx, dir, name, bytes.NewReader(data), false,
			func() bool { return d.isLatest(key, tok) })
		if errors.Is(err, errSuperseded) {
			return
		}
		if err != nil {
			logger().Error("run file not copied to the run database; only the volume has it", "dir", dir, "file", name, "err", err)
		}
	}()
}

// NewWriter starts a new copy of dir/name, replacing the previous one (like
// os.Create truncating a file), and returns a writer that appends to it. Its
// Write, Close and Abort never block on the database and never fail.
func (d *DB) NewWriter(dir, name string) io.WriteCloser {
	w := &streamWriter{d: d, dir: dir, name: name, key: dir + "/" + name,
		notify: make(chan struct{}, 1), done: make(chan struct{})}
	if err := validKey(dir, name); err != nil {
		w.giveUp(err)
		close(w.done)
		return w
	}
	tok, ok := d.claim(w.key)
	if !ok {
		w.failed = true
		close(w.done)
		return w
	}
	w.tok = tok
	go w.run()
	return w
}

// streamWriter hands bytes to its goroutine through pending: Write appends
// (cheap, however small the writes) and pokes notify; the goroutine takes
// everything pending at once.
type streamWriter struct {
	d              *DB
	dir, name, key string
	tok            uint64

	mu      sync.Mutex
	pending []byte
	closed  bool
	aborted bool
	failed  bool

	notify chan struct{}
	done   chan struct{}
}

func (w *streamWriter) giveUp(err error) {
	w.mu.Lock()
	already := w.failed
	w.failed = true
	w.pending = nil
	w.mu.Unlock()
	if already || errors.Is(err, errSuperseded) {
		return
	}
	logger().Error("run file stream not fully copied to the run database; only the volume has all of it",
		"dir", w.dir, "file", w.name, "err", err)
}

func (w *streamWriter) poke() {
	select {
	case w.notify <- struct{}{}:
	default:
	}
}

func (w *streamWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	if w.failed || w.closed || len(p) == 0 {
		w.mu.Unlock()
		return len(p), nil
	}
	if len(w.pending)+len(p) > streamQueueBytes {
		w.mu.Unlock()
		w.giveUp(fmt.Errorf("more than %d bytes waiting for the database", streamQueueBytes))
		return len(p), nil
	}
	w.pending = append(w.pending, p...)
	w.mu.Unlock()
	w.poke()
	return len(p), nil
}

// Close ends the stream normally; the copy is then marked complete. The rest
// is stored in the background; Close does not wait for it.
func (w *streamWriter) Close() error { return w.end(false) }

// Abort ends a stream that broke off (the worker's RPC failed): what arrived
// is stored, but the copy stays marked incomplete.
func (w *streamWriter) Abort() { _ = w.end(true) }

func (w *streamWriter) end(aborted bool) error {
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		w.aborted = aborted
	}
	w.mu.Unlock()
	w.poke()
	return nil
}

// take returns what is pending and the stream's state.
func (w *streamWriter) take() (p []byte, closed, aborted, failed bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	p, w.pending = w.pending, nil
	return p, w.closed, w.aborted, w.failed
}

func (w *streamWriter) run() {
	defer close(w.done)
	defer w.d.release(w.key, w.tok)
	ctx := w.d.ctx
	gen, err := w.start(ctx)
	if err != nil {
		w.giveUp(err)
		return
	}
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()
	var buf []byte
	seq := 1
	flush := func() error {
		if len(buf) == 0 {
			return nil
		}
		if !w.d.isLatest(w.key, w.tok) {
			return errSuperseded
		}
		// Only into this generation, and only while it is still the head.
		tag, err := exec(ctx, w.d.pool, `INSERT INTO run_file (dir, name, gen, seq, data)
			SELECT $1, $2, $3, $4, $5 WHERE EXISTS (
				SELECT 1 FROM run_file_head WHERE dir = $1 AND name = $2 AND gen = $3)`,
			w.dir, w.name, gen, seq, buf)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errSuperseded
		}
		seq++
		buf = buf[:0]
		return nil
	}
	for {
		tick, shutdown := false, false
		select {
		case <-w.notify:
		case <-ticker.C:
			tick = true
		case <-w.d.closing:
			shutdown = true
		}
		p, closed, aborted, failed := w.take()
		if failed {
			return // the copy stays incomplete
		}
		buf = append(buf, p...)
		// On shutdown this last flush runs on the DB's context, which Close
		// cancels once it stops waiting (closeWait). A stream that was closed
		// normally is still marked complete, whichever signal arrived first.
		if len(buf) >= flushBytes || (tick && len(buf) > 0) || closed || shutdown {
			if err := flush(); err != nil {
				w.giveUp(err)
				return
			}
		}
		if !closed && shutdown {
			// Stored what arrived; the copy stays incomplete, and what the
			// worker still sends reaches the volume only: have the next start
			// catch up.
			w.d.mu.Lock()
			w.d.missed = true
			w.d.mu.Unlock()
			return
		}
		if !closed {
			continue
		}
		if aborted {
			return // stored what arrived; the copy stays incomplete
		}
		if _, err := exec(ctx, w.d.pool, `UPDATE run_file_head SET complete = true, updated_at = now()
			WHERE dir = $1 AND name = $2 AND gen = $3`, w.dir, w.name, gen); err != nil {
			w.giveUp(err)
		}
		return
	}
}

// start makes a fresh generation the head of dir/name (incomplete), with an
// empty chunk 0 so an empty stream reads back as an empty file.
func (w *streamWriter) start(ctx context.Context) (int64, error) {
	tx, err := w.d.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	gen, err := nextGen(ctx, tx)
	if err != nil {
		return 0, err
	}
	if _, err := exec(ctx, tx, `INSERT INTO run_file (dir, name, gen, seq, data) VALUES ($1, $2, $3, 0, ''::bytea)`,
		w.dir, w.name, gen); err != nil {
		return 0, err
	}
	if err := w.d.setHeadIfLatest(ctx, tx, w.dir, w.name, gen, false,
		func() bool { return w.d.isLatest(w.key, w.tok) }); err != nil {
		return 0, err
	}
	return gen, tx.Commit(ctx)
}

// Close stops starting new copies, lets the running ones store what they hold
// (bounded by closeWait), then closes the pool (bounded too). The RunStore keeps
// serving while this runs; anything it writes from now on stays on the volume
// only, which MissedWrites reports so the caller can mark the volume for the
// next start's catch-up backfill.
func (d *DB) Close() {
	d.mu.Lock()
	if d.isClosing {
		d.mu.Unlock()
		return
	}
	d.isClosing = true
	close(d.closing)
	d.mu.Unlock()

	if !waitTimeout(func() { d.wg.Wait() }, closeWait) {
		logger().Warn("closing the run database with copies still pending", "wait", closeWait)
	}
	d.cancel()
	if !waitTimeout(d.pool.Close, closeWait) {
		logger().Warn("run database pool did not close in time", "wait", closeWait)
	}
}

// waitTimeout runs fn and reports whether it returned within d.
func waitTimeout(fn func(), d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		fn()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// MissedWrites reports whether writes arrived after Close began that were not
// copied: a refused new copy, or a stream still open at shutdown.
func (d *DB) MissedWrites() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.missed
}
