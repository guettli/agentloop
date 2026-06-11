## Scope
Wire end-to-end conditional GETs (`If-None-Match` → 304 → promote `fetched_at`, skip decode) for the four high-traffic dirty keys the Reconciler owns: `issues/{n}`, `pulls/{n}`, `issues/{n}/comments`, `pulls/{n}/comments`, `issues/{n}/labelevents`. `pulls/{n}/ci` is deferred (it folds two GitHub endpoints — see *Out of scope*). The `forge_etags` ledger, schema, and `Get/Set/Touch` API already exist (`internal/forgemirror/etag.go`); this issue plugs them in.

Non-GitHub backends (GitLab, Gitea, Forgejo) keep current unconditional behaviour and report `notModified=false, etag=""` — ETag handling on those forges is not load-bearing for the GitHub-quota argument and can land later.

## Step 1 — extend `forgemirror.Fetcher` to carry ETag in/out
`internal/forgemirror/reconcile.go`: change every Fetcher method signature so it both accepts the previously-stored ETag and reports the new one (`""` when the backend does not surface one):

```go
type Fetcher interface {
    FetchIssue(ctx context.Context, n int, ifNoneMatch string) (row IssueRow, etag string, notModified bool, err error)
    FetchPR(ctx context.Context, n int, ifNoneMatch string) (row PRRow, etag string, notModified bool, err error)
    FetchComments(ctx context.Context, kind string, n int, ifNoneMatch string) (rows []CommentRow, etag string, notModified bool, err error)
    FetchLabelEvents(ctx context.Context, n int, ifNoneMatch string) (rows []LabelEventRow, etag string, notModified bool, err error)
    FetchCI(ctx context.Context, prNumber int) (headSHA, branch, status string, err error) // unchanged for now
}
```

A non-conditional caller may pass `""`; an implementation that does not support conditional GETs returns `notModified=false, etag=""` and the existing row, so the Reconciler path is unchanged for them.

## Step 2 — Reconciler reads / writes `forge_etags` around each fetch
In `internal/forgemirror/reconcile.go` `fetchAndStore`, around each `case` branch that calls a `Fetcher.Fetch*`:

```go
prev, _, _, _ := r.m.GetETag(key)        // "" if never recorded
row, newETag, notModified, err := r.f.FetchIssue(ctx, n, prev)
if err != nil { return err }
now := r.m.now()
if notModified {
    return r.m.TouchFetchedAt(key, now)   // promote fetched_at, skip Upsert
}
if _, err := r.m.UpsertIssue(row); err != nil { return err }
if newETag != "" {
    return r.m.SetETag(key, newETag, now)
}
return nil
```

Mirror the same shape in the `kindPR`, `kindIssueComments`, `kindPRComments`, `kindLabelEvents` branches. `kindPRCI` is left unchanged (see *Out of scope*). A 304 is also a successful reconcile, so `r.m.recordReconcile("ok")` should still fire in `reconcileOne` — no change needed there since success is "no error".

The `now` source must come from `m.now` (already used by `Mirror`) so tests stay deterministic — expose `Mirror.Now()` or read it as today.

## Step 3 — add conditional GET helpers on `*tracker.Client` (GitHub-direct REST)
`internal/tracker/tracker.go` already drops below the forge abstraction in `githubBranchSHA` (line 448) and `githubMergeability` (line 730). Reuse that pattern. Add a shared helper:

```go
// getJSONConditional issues a GET with optional If-None-Match. On 200 it
// decodes into out; on 304 it returns notModified=true and the previous ETag.
// 404 maps to forges.ErrNotFound; 403/429 to newHTTPRateLimitError.
func (c *Client) getJSONConditional(ctx context.Context, url, ifNoneMatch string, out any) (etag string, notModified bool, err error)
```

Auth headers vary per backend (`Bearer` for GitHub, `token` for Gitea/Forgejo). The helper is GitHub-specific for now; non-GitHub backends will not call it.

Add four conditional fetch methods to `*tracker.Client`, each calling the helper and returning the same shape:

- `FetchIssueConditional(ctx, n, ifNoneMatch) (forges.Issue, string /*etag*/, bool /*notModified*/, error)` → `GET /repos/{owner}/{repo}/issues/{n}`
- `FetchPRConditional(ctx, n, ifNoneMatch) (*PRDetail, string, bool, error)` → `GET /repos/{owner}/{repo}/pulls/{n}` (this already returns the nullable `mergeable` field, so `githubMergeability` becomes its first caller in fast-path / can stay as a fallback — leave `githubMergeability` alone in this PR to keep blast radius small; the new method reuses the same JSON shape but adds ETag plumbing).
- `FetchIssueCommentsConditional(ctx, n, ifNoneMatch) ([]forges.Comment, string, bool, error)` → `GET /repos/{owner}/{repo}/issues/{n}/comments?per_page=100`. **Pagination:** apply `If-None-Match` only to page 1. On 304 trust no-change (matches GitHub's documented contract for paged list endpoints). On 200, page-walk via `Link: rel="next"` without conditional headers and record only page 1's ETag.
- `FetchLabelEventsConditional(ctx, n, ifNoneMatch) ([]LabelEvent, string, bool, error)` → `GET /repos/{owner}/{repo}/issues/{n}/events?per_page=100`, filter to `labeled`/`unlabeled` events (matching today's `ListIssueLabelEvents` mapping). Same first-page-ETag pagination rule.

Base URL selection (api.github.com vs `/api/v3`) and `apiBase` test override follow the same pattern already used by `githubMergeability` (line 731-737) — factor that into a small `c.githubAPIBase()` helper while we're here.

## Step 4 — `CachedClient` becomes the Reconciler's conditional adapter
`internal/tracker/cached.go` currently implements `forgemirror.Fetcher` by forwarding to the high-level `c.under` methods. Update each `Fetch*` method to match the new signature, then:

- If `under.(*Client)` (and `ftype == forges.GitHub`): dispatch to the conditional helper from step 3.
- Otherwise: call the existing `c.under.Get*` and return `etag=""`, `notModified=false` (preserves today's behaviour exactly).

Concretely:

```go
func (c *CachedClient) FetchIssue(ctx context.Context, n int, ifNoneMatch string) (forgemirror.IssueRow, string, bool, error) {
    if cl, ok := c.under.(*Client); ok && cl.ftype == forges.GitHub {
        i, etag, nm, err := cl.FetchIssueConditional(ctx, n, ifNoneMatch)
        if err != nil { return forgemirror.IssueRow{}, "", false, err }
        if nm { return forgemirror.IssueRow{}, etag, true, nil }
        return issueRowFromForge(i), etag, false, nil
    }
    i, err := c.under.GetIssue(ctx, n)
    if err != nil { return forgemirror.IssueRow{}, "", false, err }
    return issueRowFromForge(i), "", false, nil
}
```

Same shape for PR, comments, label events. `FetchCI` is unchanged.

## Step 5 — tests
- **`internal/forgemirror/reconcile_test.go`**: extend `fakeFetcher` with a `notModifiedAfter int` knob. New cases:
  - `TestReconcilerStoresETagOnFirstFetch` — after one successful FetchIssue, `m.GetETag(IssueKey(n))` returns the etag the fake emitted.
  - `TestReconciler304SkipsUpsert` — second MarkDirty produces a Fetch where `notModified=true`; assert `m.GetIssue(n)` still shows the *original* fetched body (no overwrite) but `fetched_at` advanced (compare via `GetETag` fetchedAt).
  - `TestReconcilerSendsPrevETag` — assert the fake received the previously-stored ETag as `ifNoneMatch` on the second call.
- **`internal/tracker/tracker_test.go`** (or a new `tracker_conditional_test.go`): `httptest.NewServer` returning ETag `"abc"` on first call and `304` on second when `If-None-Match: "abc"`. Bind a `Client` with `ftype = forges.GitHub` and `apiBase = ts.URL`; call `FetchIssueConditional` twice and assert (etag="abc", notModified=true) on the second. Same for the comments endpoint with two pages on page-1 200 and a 304 short-circuit.
- **`internal/tracker/cached_test.go`**: verify a non-GitHub backend bypasses the conditional path (`notModified=false`, no `If-None-Match` header on the wire).

## Step 6 — metrics & logs
The existing `recordReconcile("ok")` lumps 200 and 304 together. Add one counter increment for the 304 fast path in `reconcileOne` (e.g. `r.m.recordReconcile("notmodified")`) so we can see the API-cost reduction in `internal/forgemirror/metrics.go`. Bump `Metrics.RecordReconcile` to accept the new value — confirm existing label cardinality and grep callers; if the metrics surface is small the bump is mechanical.

## Out of scope (deferred follow-up)
- **`pulls/{n}/ci`** — combined CI verdict folds two endpoints (workflow runs + commit statuses). A correct conditional scheme either stores two sub-ETags or hashes the combined verdict; either is a separable change. Today's 30-second `ciCacheTTL` already throttles this path.
- **Non-GitHub conditional GETs** — Gitea/Forgejo accept `If-None-Match` on some endpoints but not all; GitLab uses `X-Cache-Key`/`Last-Modified` more reliably. Add per-backend conditional adapters in a follow-up; the new Fetcher signature is forward-compatible.
- **`ResyncLists`** (hourly backstop) — list endpoints could carry ETags too, but UpsertX is already idempotent + `updated_at`-guarded, so the on-the-wire body is the only waste. Tackle once the per-key path lands.

## Update questions.md #5
Flip the decision note: ETag/304 is now wired for the four point-fetch keys; CI and non-GitHub backends remain on the deferred list with the rationale above.
