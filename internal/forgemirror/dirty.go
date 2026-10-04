package forgemirror

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// MarkDirty records that resource key needs re-fetching. If the key is already
// queued it leaves dirty_at untouched, so a burst of events on one resource
// stays anchored to its first mark (the debounce anchor) and collapses to a
// single GET. It is safe to call from any goroutine (webhook handlers, the
// CachedClient read path).
func (m *Mirror) MarkDirty(key ResourceKey) error {
	now := rfc3339(m.now())
	// On conflict, bump seq (so a re-mark landing while the Reconciler is mid-GET
	// is not lost — clearDirty only deletes when seq is unchanged) and pull
	// dirty_at back to min(existing, now). For a normal burst the existing
	// dirty_at is already in the past, so min keeps it (debounce anchor
	// preserved); but if a prior GET failure pushed dirty_at into the future
	// (backoff), a genuinely new event resets it to now so the fresh change is
	// not buried behind the backoff window.
	_, err := m.db.Exec(`
		INSERT INTO dirty_queue (loop, resource_key, dirty_at, attempts, seq)
		VALUES (?, ?, ?, 0, 0)
		ON CONFLICT(loop, resource_key) DO UPDATE SET
			seq = seq + 1,
			dirty_at = MIN(dirty_queue.dirty_at, excluded.dirty_at)`, m.loop, key.String(), now)
	if err != nil {
		return fmt.Errorf("forgemirror: mark dirty %s: %w", key, err)
	}
	m.recordDirtyMarked()
	return nil
}

// dueItem is one row selected from the dirty queue for reconciliation. seq is
// captured so the clear after a successful GET can detect a concurrent re-mark.
type dueItem struct {
	key      ResourceKey
	attempts int
	seq      int64
}

// dueKeys returns the dirty rows whose debounce/backoff window has elapsed
// (dirty_at + debounce <= now). When ignoreDebounce is true (startup drain),
// every queued row is returned regardless of age.
func (m *Mirror) dueKeys(debounce time.Duration, ignoreDebounce bool) ([]dueItem, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if ignoreDebounce {
		rows, err = m.db.Query(`SELECT resource_key, attempts, seq FROM dirty_queue WHERE loop=? ORDER BY dirty_at`, m.loop)
	} else {
		cutoff := rfc3339(m.now().Add(-debounce))
		rows, err = m.db.Query(`SELECT resource_key, attempts, seq FROM dirty_queue WHERE loop=? AND dirty_at <= ? ORDER BY dirty_at`, m.loop, cutoff)
	}
	if err != nil {
		return nil, fmt.Errorf("forgemirror: select due keys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []dueItem
	for rows.Next() {
		var (
			k        string
			attempts int
			seq      int64
		)
		if err := rows.Scan(&k, &attempts, &seq); err != nil {
			return nil, fmt.Errorf("forgemirror: scan due key: %w", err)
		}
		out = append(out, dueItem{key: ResourceKey(k), attempts: attempts, seq: seq})
	}
	return out, rows.Err()
}

// clearDirty deletes a successfully reconciled key from the queue, but only if
// its seq still matches the value captured when it was selected. A concurrent
// MarkDirty (e.g. a webhook landing during the GET) bumps seq, so the delete
// matches nothing and the key stays queued for another reconcile — no
// invalidation is lost.
func (m *Mirror) clearDirty(key ResourceKey, seq int64) error {
	if _, err := m.db.Exec(`DELETE FROM dirty_queue WHERE loop=? AND resource_key=? AND seq=?`, m.loop, key.String(), seq); err != nil {
		return fmt.Errorf("forgemirror: clear dirty %s: %w", key, err)
	}
	return nil
}

// failDirty bumps the attempt count, records the error, and pushes dirty_at
// forward by an exponential backoff so the row is retried later. The bit stays
// set, so a forge outage delays an update but never drops it.
func (m *Mirror) failDirty(key ResourceKey, attempts int, cause error, backoff time.Duration) error {
	next := rfc3339(m.now().Add(backoff))
	if _, err := m.db.Exec(`
		UPDATE dirty_queue SET attempts=?, last_error=?, dirty_at=? WHERE loop=? AND resource_key=?`,
		attempts+1, cause.Error(), next, m.loop, key.String()); err != nil {
		return fmt.Errorf("forgemirror: fail dirty %s: %w", key, err)
	}
	return nil
}

// DirtyDepth returns the number of un-drained rows in the dirty queue. Exposed
// for the dirty_queue_depth gauge and tests.
func (m *Mirror) DirtyDepth() (int, error) {
	var c int
	if err := m.db.QueryRow(`SELECT COUNT(*) FROM dirty_queue WHERE loop=?`, m.loop).Scan(&c); err != nil {
		return 0, fmt.Errorf("forgemirror: dirty depth: %w", err)
	}
	return c, nil
}

// IsDirty reports whether key is currently queued for reconcile. The
// CachedClient read path uses it to fall through to "serve current row" while a
// refresh is pending.
func (m *Mirror) IsDirty(key ResourceKey) (bool, error) {
	var one int
	err := m.db.QueryRow(`SELECT 1 FROM dirty_queue WHERE loop=? AND resource_key=?`, m.loop, key.String()).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("forgemirror: is dirty %s: %w", key, err)
	}
	return true, nil
}
