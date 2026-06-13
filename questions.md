# Open questions surfaced while implementing ISSUE-329 (forge mirror)

These were hit during implementation. I made a reasonable decision for each and kept
going; flagged here for review. Each notes **Decision taken** so nothing is blocked.

## 1. Mirror + Reconciler lifecycle vs. the per-tick tracker

`scheduler.go:runLoopWithDispatcher` builds a fresh `tracker.New(...)` and a fresh
`loop.Runner` on **every tick** (called from `tickOnce`). The mirror, by contrast, must be
**process-lifetime per loop**: a PV-backed sqlite DB plus a long-lived Reconciler goroutine
with its own debounce ticker. We cannot open/close it per tick.

**Decision taken:** introduce a process-lifetime, per-loop registry (`forgemirror.Registry`)
created once in `daemon.go` and threaded into the scheduler options. `runLoopWithDispatcher`
asks the registry for the loop's `*tracker.CachedClient` (get-or-create: opens the DB, starts
the Reconciler, kicks off ColdSync on first use) instead of calling `tracker.New` directly.
The registry is closed on daemon shutdown. Non-daemon entrypoints (`runissue`, etc.) keep
using `tracker.New` directly — they are one-shot and do not benefit from a persistent mirror.

Open for review: is a registry owned by the daemon command acceptable, or do you want the
mirror lifecycle expressed differently (e.g. owned by the Runner with explicit Start/Stop)?

--> Has your decision drawbacks?

## 2. forgemirror metrics don't fit the tick-snapshot `metrics.Registry`

`internal/metrics` is built around a per-tick `Snapshot` of fixed integer fields folded in at
the end of each `Runner.Run`. forgemirror counters (hit/miss/reconcile/resync) are
**event-driven** and incremented by the Reconciler goroutine and CachedClient outside any tick.

**Decision taken:** add a small, separate, concurrency-safe labeled-counter facility to
`internal/metrics` (`Registry.AddForgeCounter(name, labels, delta)` + Render output) that the
mirror increments directly. It renders alongside the tick counters on `/metrics`. The mirror
depends only on a tiny `forgemirror.Metrics` interface so the package stays decoupled and
testable; the daemon passes a Registry-backed adapter.

Open for review: acceptable, or would you prefer the mirror counters live in their own
exposition path / package?

--> Did you use the prompetheus package for that? Would it be useful?

## 3. webhook handler → MarkDirty plumbing

The webhook HTTP handler lives in `internal/webui` and currently only calls
`s.cfg.OnWebhook(name)`. To mark resources dirty it needs the verified body and the loop's
mirror. The handler already reads + verifies the body.

**Decision taken:** add an optional `OnWebhookDirty func(loopName string, ev webhook.Event, body []byte)`
to `webui.Config`. The handler calls it after signature verification (and before the existing
`OnWebhook` wake). The daemon wires it to compute `webhook.ResourceKeys(ev, body, resolve)` and call
`MarkDirty` on the loop's mirror via the registry. `internal/webui` does not import
`forgemirror` — it only passes the verified event + body back out.

## 4. ResourceKeys return type + CI SHA→PR resolution

The plan names `webhook.ResourceKeys(ev, body) []ResourceKey` and puts the `ResourceKey`
type in `forgemirror/keys.go`. Two wrinkles:

- **Type ownership:** to avoid a second key type, `webhook.ResourceKeys` returns
  `[]forgemirror.ResourceKey`, so `internal/webhook` imports `internal/forgemirror`. No cycle
  (forgemirror does not import webhook). **Decision taken:** accept this import.
- **CI events can't be resolved from the body alone:** `check_run`/`check_suite`/`workflow_run`/
  `status`/`pipeline` only carry a head SHA (+ branch), and the plan resolves the PR by matching
  that SHA against `prs.head_sha` in the mirror. So `ResourceKeys` takes a resolver:
  `ResourceKeys(ev Event, body []byte, resolvePR func(sha, branch string) (int, bool)) []ResourceKey`.
  The daemon backs `resolvePR` with `Mirror.PRNumberByHeadSHA` / `…ByBranch`. A nil resolver or a
  no-match drops the CI hint (nothing to mirror), matching the plan's "if no open PR matches … the
  hint is dropped".

--> Has your decision drawbacks?

## 5. Conditional requests (ETag / If-None-Match / 304) not wired

The plan's reconcile step 1 is a conditional GET that promotes `fetched_at` on a 304 without
re-decoding. The forge abstraction (`github.com/git-pkgs/forge`) does not expose response ETags
or accept `If-None-Match` through `internal/tracker`'s methods, so threading real conditional
requests would require changes down in the forge wrapper.

**Decision taken:** ship the `forge_etags` table + `Get/SetETag` ledger and always stamp
`fetched_at`, but the Reconciler issues **unconditional** GETs for now (no 304 short-circuit).
Correctness is unaffected — the hourly resync / freshness logic only needs `fetched_at`. The
304 optimization is a follow-up once the forge layer surfaces ETags. The Reconciler talks to a
`forgemirror.Fetcher` interface (implemented by a tracker-backed adapter) so forgemirror does not
import `internal/tracker`.

--> Has your decision drawbacks?

## 6. Label-events get their own resource key

The plan's canonical key set is issues/{n}, issues/{n}/comments, pulls/{n}, pulls/{n}/comments,
pulls/{n}/ci — no label-events key — and the read-freshness table gates label events on
"issues/N not dirty". Fetching label events inside every issue reconcile would add a second
(GitHub-only) GET to every issue refresh, even though only resolveMultiLoop (multi-labelled
issues) consumes them.

**Decision taken:** add a distinct `LabelEventsKey(n)` = `issues/{n}/labelevents`. The CachedClient
MarkDirty's it lazily on a label-events read miss, so issue reconciles stay one GET and label-event
timing stays independent and lazy. Minor deviation from the 5-key set; behaviourally matches "lazy
on first read".

--> Has your decision drawbacks?

## 7. Reconciler retry timing

dirty_at is the debounce anchor for coalescing a burst (ON CONFLICT DO NOTHING keeps the first
mark's dirty_at). A row is "due" when now >= dirty_at + debounce. On a failed GET the Reconciler
bumps attempts, records last_error, and sets dirty_at = now + backoff (exponential, capped), so the
next due time is ~now+backoff (plus one negligible debounce). The bit stays set, so reconciliation
is self-healing. **Decision taken:** accept the extra ~debounce on retries as negligible vs. the
seconds-scale backoff.

--> Has your decision drawbacks?

## 8. CachedClient read policy — pragmatic deviations from strict "reads never GET"

The approved plan says the read path never issues a forge GET. Implementing that *strictly*
against the real `tracker.Tracker` surface turned out to be unsafe or impossible for a few
methods, so the CachedClient uses **mirror-first with populate-on-miss** for point reads and
**pure-mirror** for lists. Concretely:

- `ListIssuesByLabel`, `ListPRsByLabel`: **pure-mirror** (empty if unpopulated). ColdSync + the
  hourly resync own these lists. Matches the plan.
- `ListIssueLabelEvents`: **pure-mirror + MarkDirty(LabelEventsKey)** on a miss. resolveMultiLoop
  already tolerates an empty/unknown timeline (falls back), so eventual is safe. Matches the plan.
- `GetIssue`, `GetPR`: **mirror-first; on a hard miss, populate via one underlying GET + UpsertX.**
  Reason: returning a false `ErrNotFound` for an issue/PR the mirror simply hasn't learned yet would
  make the loop treat a live issue as deleted — a destructive misread. On a hit, serve the mirror
  and MarkDirty for eventual freshness.
- `ListIssueComments` / `ListPRComments`: **mirror-first; populate-on-miss** (count 0 and not yet
  populated). Reason: the snapshot-diff in internal/loop/snapshot.go must not see "zero comments"
  when the mirror is merely unpopulated (the caveat already noted in the plan).
- `FindPRByBranchPrefix`: **mirror-first; fall through to underlying on a miss + UpsertPR.** Reason:
  the agent opens its PR from inside a worker Pod, so the daemon's CachedClient never sees that
  write — only a webhook does. The loop must be able to find a just-opened PR, so a miss falls
  through rather than waiting up to a reconcile/resync.
- `GetCIStatus`: **now mirrored as a verdict cache (schema v2 `ci_status` table).** Rather than
  decomposing into workflow-runs + commit-statuses, the mirror caches the *combined* verdict keyed by
  head SHA. `GetCIStatus` serves a **terminal** verdict (success|failure) from the cache within a
  short TTL (`ciCacheTTL`=30s); a **pending** verdict is never cached and always re-fetched live, and
  a check_run/status webhook → `pulls/{n}/ci` reconcile refreshes the cached verdict via `FetchCI`.
  This gives a real cache hit for a busy poll loop on a settled PR while keeping the merge gate
  correct (pending is always live; the TTL bounds a re-run changing a terminal verdict).
- `ListWorkflowRuns`: **still passes through to the live client.** It is repo-wide and sha-less (used
  by checkCIWorkflows for failure-issue creation, not the per-PR gate); caching it has little value
  and a different shape, so it stays live.

Net: the common case (resource already in the mirror) never GETs, write-through keeps
read-your-writes, and lists are pure-mirror — but point reads populate-on-miss rather than risk a
false negative. **This is effectively the original "refresh-on-miss" read model for point lookups,
not strict pure-mirror.** If you want strict no-GET point reads (accepting false-ErrNotFound and a
live-only CI gate), say so and I'll flip GetIssue/GetPR/comments to MarkDirty-and-return-empty.

Write methods forward to the underlying client, then **write-through the known mutation to the
mirror row in place** (labels/body/state — no GET) and MarkDirty for the authoritative refresh, so
a read-after-write sees the change immediately without a fetch.

## 9. Live deployment findings (issue #329 rollout)

Deployed to the live cluster (agentloop.thomas-guettler.de) and tested end-to-end.

**Working (verified live):**
- ColdSync: `sharedinbox` seeded 107 issues / 3 PRs, `agentloop` 174 issues / 6 PRs.
- `forgemirror_resync_total{loop="agentloop",trigger="startup"}=1` and
  `forgemirror_resync_total{loop="sharedinbox",trigger="startup"}=1` on `/metrics`.
- Full receive→mirror pipeline: a correctly-signed `issues` delivery to
  `/webhooks/agentloop` returned 202, then `forgemirror_dirty_marked_total{loop="agentloop"}=1` and
  `forgemirror_reconcile_total{loop="agentloop",result="ok"}=1` — i.e. signature verify →
  ResourceKeys → MarkDirty → Reconciler GET → mirror upsert all work in prod.
- Webhook install now runs per-loop after git-sync (fixed the startup race).

**Blocked — NOT a code issue, needs operator action: forge token scopes.**
Auto-install is attempted correctly but both forges reject it for permissions:
- GitHub (`guettli/agentloop`): `404` listing hooks → the `GITHUB_TOKEN` in
  agentloop-secrets lacks `admin:repo_hook` (classic) / `Webhooks: read & write`
  (fine-grained). GitHub returns 404 (not 403) when the token can't see hooks.
- Codeberg (`guettli/sharedinbox`): `403 "user should be an owner or a
  collaborator with admin write"` → the `GITEA_TOKEN`'s user needs repo
  owner/admin + `write:repository` scope.
ACTION: re-issue both tokens with hook-admin scope and re-run
`task k8s-create-agentloop-secret` (or `kubectl patch` the secret). The daemon
re-attempts install once per loop per restart; the error log now names the scope.

**Observed, pre-existing, out of scope:** the `agentloop` loop fails to start an
agent for issue #299 with `git fetch ... could not read Username for github.com`
(a worktree/credential setup error in the agent-prep path, unrelated to the
mirror). Worth a separate look.
