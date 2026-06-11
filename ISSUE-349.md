I have enough. Writing the plan.

## Goal

`CachedClient.listComments` (internal/tracker/cached.go:115) populates from the live forge whenever the mirror has zero comment rows. For an issue/PR with genuinely no comments, `len(rows) > 0` is never true, so every snapshot-diff tick GETs the comments live — defeating the mirror exactly for the long tail of comment-less issues/PRs that the loop polls most often.

Fix: track a per-key "comments populated" marker so `listComments` can serve an empty-but-populated set straight from the mirror, with zero forge calls.

## Approach

Reuse `forge_etags` as the populated-marker ledger (it is already documented in internal/forgemirror/etag.go:10 as "the generic per-resource last-refresh ledger… re-used beyond ETags"). Every successful `ReplaceComments` records the comments `ResourceKey` in `forge_etags`. The cached read consults that ledger plus the dirty queue and only falls through to the live client when the key has never been populated.

This keeps the mark and the row writes inside the same transaction so a crash mid-populate cannot leave a stale "populated, zero rows" marker.

## Changes

### 1. internal/forgemirror/comments.go

- Change `ReplaceComments(kind string, n int, comments []CommentRow) error` so it also stamps `forge_etags` with `CommentsKey(kind, n)` inside the same transaction:
  - Within the existing tx (after the inserts), execute the same upsert as `SetETag` (etag empty string, `fetched_at = m.now()`) against `forge_etags`. Keeping it in the tx is important: an external `SetETag` call after `Commit` would mark "populated" even if a later crash truncated the inserts before commit. Same tx = atomic.
- Add a new public method:
  ```go
  // CommentsPopulated reports whether the comment list for parent (kind, n)
  // has been fully populated by a prior ReplaceComments. The CachedClient
  // uses it to serve an empty-but-mirrored set without a live GET — the
  // distinction between "not mirrored yet" and "genuinely zero comments"
  // that CommentCount alone cannot make.
  func (m *Mirror) CommentsPopulated(kind string, n int) (bool, error)
  ```
  Implementation: `SELECT 1 FROM forge_etags WHERE resource_key = ?` with `CommentsKey(kind, n).String()`. Returns `(false, nil)` on `sql.ErrNoRows`.

- Drop the dangling `// It pairs with HasComments.` line on `CommentCount` (internal/forgemirror/comments.go:54) — `HasComments` was never written. Rewrite the doc comment to point at `CommentsPopulated`.

### 2. internal/tracker/cached.go — `listComments` (line 115)

Replace the current `len(rows) > 0` check with:

```go
func (c *CachedClient) listComments(ctx context.Context, kind string, n int, fetch func(context.Context, int) ([]forges.Comment, error)) ([]forges.Comment, error) {
    populated, perr := c.mirror.CommentsPopulated(kind, n)
    if perr == nil && populated {
        var (
            rows []forgemirror.CommentRow
            err  error
        )
        if kind == "pr" {
            rows, err = c.mirror.ListPRComments(n)
        } else {
            rows, err = c.mirror.ListIssueComments(n)
        }
        if err == nil {
            return forgeCommentsFromRows(rows), nil
        }
    }
    // Not populated yet (or mirror error): one live GET to seed the mirror.
    comments, ferr := fetch(ctx, n)
    if ferr != nil {
        return nil, ferr
    }
    _ = c.mirror.ReplaceComments(kind, n, commentRowsFromForge(comments))
    return comments, nil
}
```

Notes:
- The CachedClient never invalidates the populated marker — a webhook-driven `CreateComment` only `MarkDirty`s the comments key (internal/tracker/cached.go:226). The Reconciler then re-fetches and calls `ReplaceComments`, which re-stamps the etag row (already a no-op upsert) and atomically refreshes the row set. So the cached read keeps serving the previous populated set until the Reconciler swaps it; that matches existing semantics for the issue/PR rows.
- We do not consult `IsDirty` in the read path: serving the stale populated set while a refresh is queued is consistent with how `GetIssue`/`GetPR` already behave.

### 3. internal/forgemirror/crud_test.go

Extend `TestReplaceComments` (currently around line 158):
- After the first `ReplaceComments`, assert `CommentsPopulated("issue", 5) == true` and `GetETag(CommentsKey("issue", 5))` returns `ok=true`.
- Add a sub-case calling `ReplaceComments("issue", 6, nil)` (zero comments) and assert `CommentCount == 0 && CommentsPopulated == true`.
- Assert `CommentsPopulated("issue", 999) == false` for an untouched key.

### 4. internal/tracker/cached_test.go

Add two tests next to `TestCachedGetIssueServedFromMirrorNoGet`:

- `TestCachedListIssueCommentsEmptyPopulatedNoGet`:
  Seed via `m.ReplaceComments("issue", 10, nil)`. Call `c.ListIssueComments(ctx, 10)` three times. Assert: returns empty slice, and a counter on `countingTracker.ListIssueComments` (add `listIssueCommentsCalls int32`) is `0`. This is the regression guard for #349.

- `TestCachedListIssueCommentsUnpopulatedDoesGet`:
  No seed. `countingTracker.ListIssueComments` returns one comment. Call `c.ListIssueComments` twice. Assert: first call hits the forge once and seeds the mirror; second call is served from the mirror (counter still 1) and `CommentsPopulated == true`.

- Mirror the two tests for `ListPRComments`.

The existing `countingTracker.ListIssueComments`/`ListPRComments` need an atomic counter and a configurable return slice (currently always `nil, nil`). Wire those in minimally without touching unrelated tests.

### 5. Out of scope

- No schema change. `forge_etags` already exists (internal/forgemirror/schema_v1.sql:78) and accepts an empty etag string.
- No change to `Reconciler.fetchAndStore`'s comments branches — it already calls `ReplaceComments`, which now stamps the marker.
- No change to webhook-driven `CreateComment` / `MarkDirty` flow.
- `CommentCount` stays — it has callers in tests; the doc comment is corrected, the function is unchanged.

## Verification

- `go test ./internal/forgemirror/... ./internal/tracker/...`
- The two new `cached_test.go` cases are the load-bearing regression guards: comment-less issues must be served from the mirror with **zero** forge GETs across repeated reads.
