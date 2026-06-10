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
	_, err := m.db.Exec(`
		INSERT INTO dirty_queue (resource_key, dirty_at, attempts)
		VALUES (?, ?, 0)
		ON CONFLICT(resource_key) DO NOTHING`, key.String(), now)
	if err != nil {
		return fmt.Errorf("forgemirror: mark dirty %s: %w", key, err)
	}
	m.recordDirtyMarked()
	return nil
}

// dueItem is one row selected from the dirty queue for reconciliation.
type dueItem struct {
	key      ResourceKey
	attempts int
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
		rows, err = m.db.Query(`SELECT resource_key, attempts FROM dirty_queue ORDER BY dirty_at`)
	} else {
		cutoff := rfc3339(m.now().Add(-debounce))
		rows, err = m.db.Query(`SELECT resource_key, attempts FROM dirty_queue WHERE dirty_at <= ? ORDER BY dirty_at`, cutoff)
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
		)
		if err := rows.Scan(&k, &attempts); err != nil {
			return nil, fmt.Errorf("forgemirror: scan due key: %w", err)
		}
		out = append(out, dueItem{key: ResourceKey(k), attempts: attempts})
	}
	return out, rows.Err()
}

// clearDirty deletes a successfully reconciled key from the queue.
func (m *Mirror) clearDirty(key ResourceKey) error {
	if _, err := m.db.Exec(`DELETE FROM dirty_queue WHERE resource_key=?`, key.String()); err != nil {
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
		UPDATE dirty_queue SET attempts=?, last_error=?, dirty_at=? WHERE resource_key=?`,
		attempts+1, cause.Error(), next, key.String()); err != nil {
		return fmt.Errorf("forgemirror: fail dirty %s: %w", key, err)
	}
	return nil
}

// DirtyDepth returns the number of un-drained rows in the dirty queue. Exposed
// for the dirty_queue_depth gauge and tests.
func (m *Mirror) DirtyDepth() (int, error) {
	var c int
	if err := m.db.QueryRow(`SELECT COUNT(*) FROM dirty_queue`).Scan(&c); err != nil {
		return 0, fmt.Errorf("forgemirror: dirty depth: %w", err)
	}
	return c, nil
}

// IsDirty reports whether key is currently queued for reconcile. The
// CachedClient read path uses it to fall through to "serve current row" while a
// refresh is pending.
func (m *Mirror) IsDirty(key ResourceKey) (bool, error) {
	var one int
	err := m.db.QueryRow(`SELECT 1 FROM dirty_queue WHERE resource_key=?`, key.String()).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("forgemirror: is dirty %s: %w", key, err)
	}
	return true, nil
}
