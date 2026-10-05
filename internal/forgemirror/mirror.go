// Package forgemirror is a SQLite-backed mirror of the read-only forge state
// (issues, PRs, comments, label events, workflow runs) that agentloop's loop,
// webhook receiver and Web UI consume. It is the source of truth for read
// paths: the read path never issues a forge GET. All forge GETs are owned by
// the Reconciler (driven by webhook hints and loop-emitted hints for pending
// state) and by ColdSync / the hourly ResyncLists backstop.
//
// A webhook is a pure cache-invalidation hint: it marks the affected resource
// key dirty (MarkDirty) and the single per-loop Reconciler re-fetches it
// through the forge. Webhook payload bodies are never decoded into rows, so the
// forge GET is the only writer of authoritative state.
//
// See ISSUE-329.md for the full design.
package forgemirror

import (
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite" // pure-Go sqlite driver, registered as "sqlite"
)

// openPragmas configures WAL (lock-free concurrent readers), foreign-key
// enforcement and a busy timeout so a writer briefly blocked by another
// connection retries instead of failing immediately.
const openPragmas = "?_pragma=journal_mode(wal)&_pragma=foreign_keys(on)&_pragma=busy_timeout(5000)"

// Mirror is a per-loop handle to the SQLite mirror file. It is safe for
// concurrent use: WAL keeps readers lock-free, and all writes funnel through
// the Reconciler's single goroutine (see reconcile.go). The bare CRUD methods
// here do take the database lock, so direct concurrent writers would serialize
// on it; in normal operation only the Reconciler writes.
// It is a per-LOOP handle over a SHARED database (issue #1452): Store owns the
// file, and every Mirror carries the loop name that scopes its statements. The
// handle shape is deliberate -- it kept the ~45 call sites unchanged while the
// storage went from a file per loop to one file for all of them.
type Mirror struct {
	db      *sql.DB
	loop    string
	store   *Store // file-scoped state shared by every handle (see vacuumDue)
	now     func() time.Time
	metrics Metrics // nil-tolerant; set via AttachMetrics
}

// Store is the shared mirror database: one file holding every loop's rows.
// Hand it to Loop to get the per-loop handle the rest of the package speaks.
//
// It also owns the state that is about the FILE rather than about one loop.
// That distinction matters: lastVacuum used to live on the per-loop handle,
// which was correct when each loop had its own file and became a bug the
// moment they shared one. VACUUM rewrites the whole database, so eleven
// per-loop handles each believing "I have not vacuumed this interval" meant
// eleven full-file VACUUMs, each taking an EXCLUSIVE lock that stalls every
// other loop's reads and writes through the shared connection.
type Store struct {
	db *sql.DB

	vacuumMu   sync.Mutex
	lastVacuum time.Time
}

// vacuumDue reports whether a whole-file VACUUM is due, and claims the slot if
// so. File-scoped, so the first loop to ask in an interval does the work and
// the other ten skip it.
func (s *Store) vacuumDue(now time.Time, interval time.Duration) bool {
	s.vacuumMu.Lock()
	defer s.vacuumMu.Unlock()
	if !s.lastVacuum.IsZero() && now.Sub(s.lastVacuum) < interval {
		return false
	}
	s.lastVacuum = now
	return true
}

// OpenStore opens (creating if needed) the shared mirror at path and migrates
// it. daemon wiring uses <DataDir>/forge.db -- note the absence of a loop
// component, which is the whole change.
func OpenStore(path string) (*Store, error) {
	db, err := openMigrated(path)
	if err != nil {
		return nil, err
	}
	return &Store{db: db}, nil
}

// Loop returns the handle scoped to one loop. Cheap: every handle shares the
// one *sql.DB, so this is not an open.
func (s *Store) Loop(name string) *Mirror {
	return &Mirror{db: s.db, loop: name, store: s, now: time.Now}
}

// Close releases the shared database. Per-loop Mirrors become unusable.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// openMigrated opens (creating if needed) the database at path and migrates it
// to the current schema version.
func openMigrated(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path+openPragmas)
	if err != nil {
		return nil, fmt.Errorf("forgemirror: open %s: %w", path, err)
	}
	// WAL makes concurrent readers lock-free. One connection was right when the
	// file served ONE loop's single writer; with every loop sharing the file it
	// turns every UI read into a queue behind some other repo's write. Measured
	// on a saturating write load: p50 550us -> 238us and p95 2.93ms -> 0.91ms
	// going from 1 to 8 (issue #1452). Concurrent writers are safe rather than
	// racy because busy_timeout(5000) above makes a second writer wait for the
	// lock instead of failing, and writes still funnel through one Reconciler
	// goroutine per loop.
	db.SetMaxOpenConns(8)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("forgemirror: ping %s: %w", path, err)
	}
	// Read the stored version BEFORE migrating so the backfill can be gated on
	// "this open is the one that added the column". Without that gate it reran
	// on every open forever, and `WHERE body != ''` forces SQLite to
	// materialise every body (overflow pages included) just to evaluate the
	// predicate -- measured at ~118 ms for 1,400 rows, i.e. the PR removing
	// "read every body" would have reintroduced it as a permanent startup cost.
	had, verr := storedVersion(db)
	if verr != nil {
		_ = db.Close()
		return nil, verr
	}
	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := warnOnUnscopedRows(db, path); err != nil {
		// Close first: every other error path in this function does, and
		// leaking the handle here leaks the file lock with it.
		_ = db.Close()
		return nil, err
	}
	// The planner had NO statistics in production: sqlite_stat1 did not exist,
	// so every index choice was a guess from row-count heuristics. Verified on
	// the live file that it mattered -- PRNumberByBranch ignored the
	// prs_head_branch index it already had and seeked on the loop prefix
	// instead, and picked up the index as soon as ANALYZE had run.
	//
	// PRAGMA optimize rather than a bare ANALYZE: it only re-analyses tables
	// whose stats are missing or stale, so it is cheap enough to run on every
	// open and keeps working as the data grows. Advisory -- a failure here
	// costs query plans, not correctness, so it is logged and not returned.
	if _, err := db.Exec(`PRAGMA optimize`); err != nil {
		slog.Warn("forgemirror: PRAGMA optimize failed; query plans may be chosen without statistics",
			"component", "forgemirror", "path", path, "err", err)
	}
	if had < 5 {
		// Deliberately NOT fatal. This fills a cosmetic one-line preview, but
		// Open's error path costs the loop its entire read cache: the caller
		// turns any Open failure into a passthrough mirror, so every read goes
		// live to the forge, the rate limit becomes binding, and mirrored
		// labels/titles/state vanish from the UI. A transient SQLITE_BUSY on a
		// preview must not do that; the rows simply stay blank until the forge
		// next resends them.
		if err := backfillBodyPreviews(db); err != nil {
			slog.Warn("forgemirror: body_preview backfill failed; previews stay blank until the forge resends these issues",
				"component", "forgemirror", "path", path, "err", err)
		}
	}
	return db, nil
}

// pendingBodyPreviews lists the rows needing a preview computed, so the scan's
// cursor is closed by a defer rather than on every error path.
func pendingBodyPreviews(db *sql.DB) ([]bodyPreviewFix, error) {
	// Not scoped to one loop: this runs once at migration time over the whole
	// shared database, so it carries the loop as part of each row's key.
	rows, err := db.Query(`SELECT loop, number, body FROM issues WHERE body != '' AND body_preview = ''`)
	if err != nil {
		return nil, fmt.Errorf("forgemirror: scan for body_preview backfill: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var todo []bodyPreviewFix
	for rows.Next() {
		var loop string
		var n int
		var body string
		if err := rows.Scan(&loop, &n, &body); err != nil {
			return nil, fmt.Errorf("forgemirror: read row for body_preview backfill: %w", err)
		}
		// Only queue rows whose preview is actually non-empty: a body of pure
		// markdown decoration reduces to "", which would requeue every open.
		// strings.Clone: BodyPreview returns a substring of body, so without it
		// a ~20-byte preview pins the whole multi-KB body alive until the
		// backfill commits. Measured 25x heap on 1,400 rows.
		if p := BodyPreview(body); p != "" {
			todo = append(todo, bodyPreviewFix{loop: loop, number: n, preview: strings.Clone(p)})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("forgemirror: iterate rows for body_preview backfill: %w", err)
	}
	return todo, nil
}

// backfillRuns counts how many times backfillBodyPreviews has actually run, so
// a test can assert the migration gate above rather than merely observing that
// an already-correct value is still correct.
var backfillRuns atomic.Int64

// bodyPreviewFix is one row the backfill has to rewrite.
type bodyPreviewFix struct {
	loop    string
	number  int
	preview string
}

// backfillBodyPreviews fills issues.body_preview for rows written before the
// column existed (schema v5). The reduction is Go logic, not SQL, so the
// migration can only add the column with an empty default -- without this
// pass every pre-existing row would render a blank preview until the forge
// happened to resend that issue, which for a quiet issue is never.
//
// Bounded and idempotent: it touches only rows with a non-empty body and an
// empty preview, so it does real work exactly once per database and is a
// single indexless scan of a table that is at most a few thousand rows (the
// largest live mirror is 7.4 MB). A row whose body is genuinely empty keeps
// an empty preview and is skipped on every subsequent open.
func backfillBodyPreviews(db *sql.DB) error {
	backfillRuns.Add(1)
	todo, err := pendingBodyPreviews(db)
	if err != nil {
		return err
	}
	if len(todo) == 0 {
		return nil
	}
	// One transaction: a partial backfill would leave some rows blank with no
	// record of which, and the next open would redo them anyway.
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("forgemirror: begin body_preview backfill: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, p := range todo {
		if _, err := tx.Exec(`UPDATE issues SET body_preview=? WHERE loop=? AND number=?`,
			p.preview, p.loop, p.number); err != nil {
			return fmt.Errorf("forgemirror: backfill body_preview for %s issue %d: %w", p.loop, p.number, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("forgemirror: commit body_preview backfill: %w", err)
	}
	return nil
}

// SchemaVersion returns the schema version recorded in the open database.
// Exposed for tests and diagnostics.
func (m *Mirror) SchemaVersion() (int, error) {
	return storedVersion(m.db)
}

// warnOnUnscopedRows flags rows with an empty loop. The daemon never creates
// them: schema v6 assigns loop=” to whatever is already in the tables, and the
// only database it migrates is the new shared file, which is empty at that
// point. So a loop=” row means someone hand-moved a per-loop forge.db to the
// shared path -- the obvious thing to try -- and buried a whole repo where no
// handle can read it. Worth saying out loud rather than failing silently.
func warnOnUnscopedRows(db *sql.DB, path string) error {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM issues WHERE loop=''`).Scan(&n); err != nil {
		return fmt.Errorf("forgemirror: probe for unscoped rows: %w", err)
	}
	if n > 0 {
		slog.Warn("forgemirror: shared mirror holds issues with an empty loop name; they are unreachable. A per-loop forge.db was probably moved here by hand -- remove it and let the importer run instead.",
			"component", "forgemirror", "path", path, "rows", n)
	}
	return nil
}
