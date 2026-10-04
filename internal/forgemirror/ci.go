package forgemirror

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// CI verdict values stored in ci_status.status. They mirror tracker's
// CIStatus* constants without importing tracker.
const (
	CIStatusSuccess = "success"
	CIStatusFailure = "failure"
	CIStatusPending = "pending"
)

// SetCIStatus upserts the combined CI verdict for a head SHA, stamping
// fetched_at with the mirror clock. Written from a CI reconcile (the result of
// the underlying GetCIStatus reduction).
func (m *Mirror) SetCIStatus(sha, branch, status string) error {
	if sha == "" {
		return nil
	}
	_, err := m.db.Exec(`
		INSERT INTO ci_status (loop, sha, branch, status, fetched_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(loop, sha) DO UPDATE SET branch=excluded.branch, status=excluded.status, fetched_at=excluded.fetched_at`,
		m.loop, sha, branch, status, rfc3339(m.now()))
	if err != nil {
		return fmt.Errorf("forgemirror: set ci_status %s: %w", sha, err)
	}
	return nil
}

// FreshCIStatus returns the cached verdict for sha when it is a terminal
// verdict (success|failure) fetched within ttl. A pending verdict, a stale row,
// or a miss returns ok=false so the caller re-fetches live — pending CI is
// volatile and must never be served from a cache, and a terminal verdict can
// still change (a re-run), so it is only trusted briefly.
func (m *Mirror) FreshCIStatus(sha string, ttl time.Duration) (status string, ok bool) {
	var (
		st string
		ts string
	)
	err := m.db.QueryRow(`SELECT status, fetched_at FROM ci_status WHERE loop=? AND sha=?`, m.loop, sha).Scan(&st, &ts)
	if errors.Is(err, sql.ErrNoRows) || err != nil {
		return "", false
	}
	if st == CIStatusPending {
		return "", false
	}
	if m.now().Sub(parseTime(ts)) >= ttl {
		return "", false
	}
	return st, true
}
