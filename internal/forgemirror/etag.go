package forgemirror

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// SetETag records the conditional-request ETag and last-refresh time for a
// resource key. It is the generic per-resource last-refresh ledger (re-used
// beyond ETags) the Reconciler maintains.
func (m *Mirror) SetETag(key ResourceKey, etag string, fetchedAt time.Time) error {
	_, err := m.db.Exec(`
		INSERT INTO forge_etags (loop, resource_key, etag, fetched_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(loop, resource_key) DO UPDATE SET etag=excluded.etag, fetched_at=excluded.fetched_at`,
		m.loop, key.String(), etag, rfc3339(fetchedAt))
	if err != nil {
		return fmt.Errorf("forgemirror: set etag %s: %w", key, err)
	}
	return nil
}

// GetETag returns the stored ETag and last-refresh time for a key. ok is false
// when the key has never been recorded.
func (m *Mirror) GetETag(key ResourceKey) (etag string, fetchedAt time.Time, ok bool, err error) {
	var ts string
	err = m.db.QueryRow(`SELECT etag, fetched_at FROM forge_etags WHERE loop=? AND resource_key=?`, m.loop, key.String()).Scan(&etag, &ts)
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, false, nil
	}
	if err != nil {
		return "", time.Time{}, false, fmt.Errorf("forgemirror: get etag %s: %w", key, err)
	}
	return etag, parseTime(ts), true, nil
}

// TouchFetchedAt advances only the last-refresh time for a key, leaving the
// ETag unchanged. The Reconciler calls it on a 304 Not Modified (once
// conditional requests are wired) so an unchanged resource is still recorded as
// freshly checked.
func (m *Mirror) TouchFetchedAt(key ResourceKey, at time.Time) error {
	_, err := m.db.Exec(`UPDATE forge_etags SET fetched_at=? WHERE loop=? AND resource_key=?`, rfc3339(at), m.loop, key.String())
	if err != nil {
		return fmt.Errorf("forgemirror: touch fetched_at %s: %w", key, err)
	}
	return nil
}

// DeleteETag drops the stored ETag (and last-refresh time) for a key so the
// next call issues an unconditional request. Write-through paths use it after
// a mutation the loop just made, so a server-side 304 does not replay a stale
// cached payload that no longer reflects the post-mutation state (issue #555).
func (m *Mirror) DeleteETag(key ResourceKey) error {
	_, err := m.db.Exec(`DELETE FROM forge_etags WHERE loop=? AND resource_key=?`, m.loop, key.String())
	if err != nil {
		return fmt.Errorf("forgemirror: delete etag %s: %w", key, err)
	}
	return nil
}
