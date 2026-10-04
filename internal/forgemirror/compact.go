package forgemirror

import (
	"context"
	"fmt"
	"time"
)

// commentRetention is how long comments on closed issues are kept. Comments on
// open issues are never pruned (the loop may still diff them); on a busy repo
// the closed-issue history is the unbounded part.
const commentRetention = 90 * 24 * time.Hour

// vacuumInterval bounds how often Compact runs VACUUM (expensive; reclaims the
// space freed by deletes). Tracked in-memory, so at most once per interval per
// process.
const vacuumInterval = 7 * 24 * time.Hour

// Compact prunes comments older than commentRetention that belong to closed
// issues, and runs VACUUM at most once per vacuumInterval to reclaim space. It
// is safe to call frequently (e.g. each hourly resync): the delete is cheap and
// VACUUM self-limits. ctx is honoured between the two steps.
func (m *Mirror) Compact(ctx context.Context) error {
	cutoff := rfc3339(m.now().Add(-commentRetention))
	if _, err := m.db.ExecContext(ctx, `
		DELETE FROM comments
		WHERE loop=?
		  AND parent_kind='issue'
		  AND created_at < ?
		  AND parent_num IN (SELECT number FROM issues WHERE loop=? AND state='closed')`, m.loop, cutoff, m.loop); err != nil {
		return fmt.Errorf("forgemirror: compact comments: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if m.now().Sub(m.lastVacuum) < vacuumInterval {
		return nil
	}
	if _, err := m.db.ExecContext(ctx, `VACUUM`); err != nil {
		return fmt.Errorf("forgemirror: vacuum: %w", err)
	}
	m.lastVacuum = m.now()
	return nil
}
