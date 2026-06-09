## Goal

Make the `labeled` webhook delivery reliably bypass the GitHub Search-API index lag (~10–12 minutes) end-to-end, not just wake the tick. Today the webhook handler calls `OnWebhook(loopName)`, which queues a tick that still uses `Tracker.ListIssuesByLabel` (the index-delayed search) to discover work — so a webhook that fires within seconds of a fresh `loop/*` label does **not** necessarily cause the issue to be picked up sooner. The fix is to carry the affected issue number from the webhook payload through to the tick, and have the tick do a direct `Tracker.GetIssue` for that issue, augmenting (not replacing) the search path which stays as the backstop.

## In scope

- Webhook payload → "pickup hint" plumbing for GitHub `issues:labeled`, with Gitea and GitLab parity.
- Tick consumes hints alongside the existing search-based discovery; the search path remains the backstop for missed deliveries.
- Documentation update so the "Webhooks: skip the wait between ticks" section states explicitly that `labeled` is the path that eliminates the search lag, and what happens when the webhook is missed.
- Unit tests at three layers (payload parser, HTTP handler, loop runner).

## Out of scope

- Wiring webhook receipt into `scheduler` mode under Kubernetes (already noted as a gap in README; not regressing it).
- Replacing `ListIssuesByLabel` (the search path stays — it is the backstop, and it covers transitions other than `labeled` such as `unlabeled` and `closed`).
- Changes to per-issue locks, concurrency, eligibility or the rest of `start()`.

## Code changes

### 1. Webhook payload parser — `internal/webhook/webhook.go`

Add a focused helper that pulls the affected issue number and the changed label out of a `labeled`-flavoured payload:

```go
// IssueHint is the per-delivery fact extracted from a labeled / opened /
// reopened issues or pull_request payload: which issue the forge is telling
// us changed, and the action so the caller can decide whether to act
// immediately (labeled) or rely on the next periodic tick (everything else).
type IssueHint struct {
    Number int    // issue or PR number; 0 when the payload had no number
    Action string // "labeled", "opened", "reopened", "" if unknown
    Label  string // label name when Action == "labeled", "" otherwise
}

// ExtractIssueHint parses body for the per-event identity. Never returns an
// error: a payload it cannot parse yields a zero IssueHint, and the caller
// falls back to a search-based discovery on the next tick.
func ExtractIssueHint(p Provider, eventName string, body []byte) IssueHint
```

Supported shapes:

- GitHub `issues`: `{"action":"labeled","issue":{"number":42},"label":{"name":"loop/plan"}}`
- GitHub `pull_request`: `{"action":"labeled","number":17,"label":{"name":"loop/code-ci-pending"}}`
- Gitea `issues` / `pull_request`: same shape as GitHub (Gitea mirrors the GH schema).
- GitLab `Issue Hook` / `Merge Request Hook`: `{"object_attributes":{"action":"update","iid":42}, "changes":{"labels":{"previous":[...],"current":[...]}}}` — treat any `update` with a non-empty `changes.labels` as `Action="labeled"` and compute the added-label diff for `Label`.

Negative cases (no `action`, action ≠ `labeled`/`opened`/`reopened`, missing `issue.number`) return `IssueHint{}`. The struct is advisory — the caller never trusts it without re-checking the live forge state.

### 2. Wake callback carries the hint — `internal/webui` + `daemon.go`

Change the `webui.Config.OnWebhook` signature to carry the hint:

```go
type WebhookWake struct {
    Loop  string
    Hint  webhook.IssueHint // zero when there is none
}
OnWebhook func(WebhookWake)
```

`internal/webui/webhook.go` (`handleWebhook`):
- After signature verification and event classification, before calling `OnWebhook`, call `webhook.ExtractIssueHint(provider, ev.Name, body)`.
- Pass the `WebhookWake{Loop: name, Hint: hint}` into the callback.

`daemon.go` (`wake` closure):
- Add a per-loop pickup buffer guarded by a `sync.Mutex`:
  ```go
  pickup := map[string]map[int]struct{}{}
  var pickupMu sync.Mutex
  ```
- On wake: if `Hint.Number != 0 && Hint.Action == "labeled"`, insert `Number` into `pickup[loopName]`. Then do the existing non-blocking `tickChan <- struct{}{}`.
- Coalescing semantics stay identical (cap-1 channel); many hint deliveries before a tick all merge into the same set.

When the tick worker dequeues, it drains the pickup map under the mutex (atomic swap with a fresh map) and passes the snapshot down into `runAll` / `tickOnce` as a new `pickup map[string][]int` argument.

### 3. Plumb the hint to the runner

`runAll(ctx, loopDir, dataDir)` and the K8s `tickOnce` path gain a new parameter `pickup map[string][]int` (`nil` = no hints, equivalent to today's behaviour). They forward the per-loop slice as `loop.Runner.PickupHints []int`.

Add the field on the runner:

```go
// PickupHints lists issue numbers a webhook flagged as freshly labeled with
// one of this loop's InputLabels. The runner consults them in start() in
// addition to ListIssuesByLabel, so a labeled-webhook delivery shortcuts the
// forge search-index lag. Order is irrelevant; duplicates are deduped.
PickupHints []int
```

### 4. Honour the hint in `start()` — `internal/loop/loop.go`

In `start()` (line ~1871), after `inputs, err := r.Tracker.ListIssuesByLabel(ctx, p.InputLabel, p.OpenOnly)`:

```go
inputs = r.augmentWithHints(ctx, p, inputs)
```

Where `augmentWithHints` does:

1. Skip if `r.PickupHints` is empty.
2. Build a set of issue numbers already in `inputs` so we never double-add.
3. For each hint not in the set:
   - `issue, err := r.Tracker.GetIssue(ctx, num)`; on `ErrNotFound` or any other error, skip (the next tick's search will pick it up if it still applies).
   - Discard if `issue.State == "closed" && p.OpenOnly`.
   - Discard if `!hasLabel(issue, p.InputLabel)` — the live label set is authoritative; the hint may be for a different prompt or already moved on.
   - Append to `inputs`.

No other change to `start()` — eligibility, dependencies, concurrency, rate-limit and per-issue lock checks already gate execution.

### 5. README updates

- Pickup-lag paragraph (lines 614–619): replace the current wording so it reads:
  > Without webhooks, expect ~10–12 minutes of lag before a fresh `loop/*` label is picked up, because the labelled-issue search index updates with a delay. With a webhook configured for `issues` (action `labeled`), the affected issue is fetched directly by number, so pickup is sub-second. If the webhook delivery is missed (forge outage, agentloop restart, network), the search-based path is the backstop — the issue is picked up on the next periodic tick once the index catches up.
- "Webhooks: skip the wait between ticks" section: add one sentence to the existing event-list bullet about `Issues (labeled / unlabeled / edited)` clarifying that `labeled` is the one that fast-paths discovery, the others just wake the tick.

## Tests

### `internal/webhook/webhook_test.go` (extend)

- `TestExtractIssueHintGitHubIssuesLabeled` — full payload, asserts `{Number:42, Action:"labeled", Label:"loop/plan"}`.
- `TestExtractIssueHintGitHubPRLabeled` — `pull_request` payload uses top-level `number`.
- `TestExtractIssueHintGitea*` — same payload shape as GitHub.
- `TestExtractIssueHintGitLabIssueLabeled` — `object_attributes.iid` + `changes.labels`.
- Negative: action `closed`, action missing, malformed JSON, wrong provider — all return zero `IssueHint`.

### `internal/webui/webhook_test.go` (extend)

- `TestWebhookLabeledDeliveryForwardsHint` — POST a GitHub `issues:labeled` body; assert the captured `WebhookWake.Hint.Number` matches the payload, and `OnWebhook` is called once.
- `TestWebhookNonLabeledDeliveryWakesWithoutHint` — POST an `opened` action; assert OnWebhook is called with `Hint.Action == "opened"` and the runner side will not pickup-fast-path it (handler still wakes; the tick decides).
- `TestWebhookPingDoesNotForwardHint` — unchanged behaviour, just confirms ping is still a no-op (also covers it does not panic if a hint was somehow attached).

### `internal/loop/loop_test.go` (extend)

Add a fake tracker test (`fakeTracker` already exists in the test file based on the existing `start()` tests) that exercises:

- `TestStartPicksUpHintWhenSearchEmpty` — `ListIssuesByLabel` returns `[]`, `PickupHints=[42]`, `GetIssue(42)` returns an issue carrying the InputLabel; assert an agent is dispatched for issue 42.
- `TestStartIgnoresHintWhenLabelGone` — same setup, but `GetIssue(42)` returns an issue WITHOUT the InputLabel; assert no agent dispatched.
- `TestStartIgnoresHintNotFound` — `GetIssue(42)` returns `forges.ErrNotFound`; assert no agent dispatched and no error bubbled up.
- `TestStartDeduplicatesHintAlreadyInSearch` — `ListIssuesByLabel` already returns issue 42; assert `GetIssue` is **not** called and the issue is processed once.

### `daemon_test.go` or new harness test

The daemon-level integration is small: assert that the wake closure inserts the issue number into the per-loop pickup map and that the next tick's snapshot drains it. A pure unit test of the closure (no actual ticking) is enough — the runner-side behaviour is covered by the loop tests above.

## Risks / open questions

- **Hint trust boundary**: the signature already proves the request came from the forge, but the parsed issue number is still untrusted user-controlled data — we therefore never act on it without a fresh `GetIssue` + `hasLabel` check.
- **GitLab `changes.labels` shape**: not every GitLab Issue Hook delivery carries a `changes.labels` block (the field is omitted when no label changed). The parser must treat that as "no hint" and not as "hint with empty label".
- **Hint accumulation under leader-failover**: in K8s `scheduler` mode (not in scope here) the hint map would have to live on the leader; today the daemon path is single-process so a process restart simply drops the in-flight hints and the search-index backstop fills the gap.
- **`OnWebhook` callback signature change**: existing call-sites in `serve.go` and `daemon.go` need updating; the no-callback (`serve`) path is unaffected because it returns 503 before reaching the wake.
