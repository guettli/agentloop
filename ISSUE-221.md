## Goal

Make a GitHub `issues:labeled` webhook delivery the canonical, sole mechanism for picking up a freshly labelled issue. Today the handler only signals "wake the tick" and the tick then re-discovers work via `Tracker.ListIssuesByLabel` (GitHub's Search API, ~10–12 min index lag) — so a webhook that arrives within seconds of a label change does not, in fact, cause the issue to be processed sooner.

Per the maintainer's direction (issue comment): **tick-based reconcile is being dropped.** This plan therefore does not treat the search path as a "backstop" — the webhook is the path. The fix is to carry the affected issue number from the webhook payload through to `start()` and process that specific issue directly, by number, via the per-issue forge API (which is consistent within seconds, not index-delayed).

## In scope

- Webhook payload → "pickup" plumbing for the `labeled` action on GitHub `issues` and `pull_request`, with Gitea and GitLab parity.
- `start()` reads the per-loop pickup set; the search-index fallback inside `start()` is removed.
- Documentation: rewrite the pickup-lag and webhook sections so they no longer describe the periodic tick as a safety net for missed deliveries; document operator re-delivery (forge "Recent Deliveries → Redeliver") as the missed-webhook recovery, since the periodic search reconcile is going away.
- Unit tests at three layers (payload parser, HTTP handler, loop runner).

## Out of scope

- The full removal of tick-based reconcile across the runner (resolveMultiLoop, finish, pollCIGates, pollPRFeedback, pollAutoMerge, notifySupervisor, checkCIWorkflows, checkIdle — all still call `ListIssuesByLabel` today). That refactor is broader than #221 and will be tracked separately; this PR removes only the `start()`-side search call and stops claiming the search is a backstop in the docs.
- Wiring webhook receipt into `scheduler` mode under Kubernetes.
- Changes to per-issue locks, concurrency, eligibility, dependencies, or rate-limit gating.

## Code changes

### 1. Webhook payload parser — `internal/webhook/webhook.go`

Add a focused helper that pulls the affected issue number out of a `labeled` payload:

```go
// IssueHint is the per-delivery fact extracted from a labeled issues /
// pull_request payload: which issue the forge is telling us was labelled,
// and the label name (for trace logging / scoping checks).
type IssueHint struct {
    Number int    // issue or PR number; 0 means "no actionable hint"
    Action string // "labeled" is the only one #221 acts on; others may surface for future use
    Label  string // label name when Action == "labeled"
}

// ExtractIssueHint parses body for the per-event identity. Never returns an
// error: a payload it cannot parse yields a zero IssueHint and the wake
// proceeds without a fast-path target.
func ExtractIssueHint(p Provider, eventName string, body []byte) IssueHint
```

Supported payload shapes:

- GitHub `issues`: `{"action":"labeled","issue":{"number":42},"label":{"name":"loop/plan"}}`
- GitHub `pull_request`: `{"action":"labeled","number":17,"label":{"name":"loop/code-ci-pending"}}`
- Gitea `issues` / `pull_request`: same shape (Gitea mirrors the GH schema).
- GitLab `Issue Hook` / `Merge Request Hook`: `{"object_attributes":{"action":"update","iid":42}, "changes":{"labels":{"previous":[...],"current":[...]}}}` — treat any `update` whose `changes.labels.current` adds a label not in `previous` as `Action="labeled"`, with `Label` set to the newly-added name (if multiple, the first).

Negative cases (action ≠ `labeled`, missing `issue.number`, malformed JSON) return zero `IssueHint`. The struct is advisory — the caller never trusts it without re-checking the live forge state.

### 2. Wake callback carries the hint — `internal/webui` + `daemon.go`

Change the `webui.Config.OnWebhook` signature:

```go
type WebhookWake struct {
    Loop string
    Hint webhook.IssueHint // zero when there is none
}
OnWebhook func(WebhookWake)
```

`internal/webui/webhook.go` (`handleWebhook`):
- After signature verification and event classification, before calling `OnWebhook`, call `webhook.ExtractIssueHint(provider, ev.Name, body)`.
- Pass `WebhookWake{Loop: name, Hint: hint}` into the callback.
- A wake with a zero hint is still delivered (existing semantics for non-`labeled` events that the rest of the runner cares about).

`daemon.go` (`wake` closure):
- Add a per-loop pickup buffer guarded by a mutex:
  ```go
  pickup := map[string]map[int]struct{}{}
  var pickupMu sync.Mutex
  ```
- On wake: if `Hint.Number != 0 && Hint.Action == "labeled"`, insert `Number` into `pickup[loopName]`. Then do the existing non-blocking `tickChan <- struct{}{}`.
- Coalescing semantics preserved (cap-1 channel); many `labeled` deliveries arriving before the tick runs all merge into the same set.
- When the tick worker dequeues, it atomically swaps the pickup map for a fresh one under the mutex and passes the snapshot down into `runAll` / `tickOnce` as a new `pickup map[string][]int` argument.

### 3. Plumb the hint to the runner

`runAll(ctx, loopDir, dataDir)` and the K8s `tickOnce` gain a `pickup map[string][]int` parameter (`nil` = no hints). They forward the per-loop slice as `loop.Runner.PickupHints []int`. The cron entrypoint (`cron.go`) passes `nil`.

Add the field on the Runner:

```go
// PickupHints lists issue numbers a webhook flagged as freshly labeled.
// start() consults them directly by number via Tracker.GetIssue, which is
// not subject to GitHub's Search-API index lag. With tick-based reconcile
// being dropped, this is the discovery path for fresh InputLabel state.
PickupHints []int
```

### 4. `start()` consumes hints, drops the search call

In `internal/loop/loop.go` `start()` (around line 1871):

- Remove `inputs, err := r.Tracker.ListIssuesByLabel(ctx, p.InputLabel, p.OpenOnly)`. (This is the change that drops tick-based reconcile for the start path — per the maintainer's direction.)
- Build `inputs` from `r.PickupHints` instead:
  ```go
  var inputs []forges.Issue
  seen := map[int]bool{}
  for _, num := range r.PickupHints {
      if seen[num] { continue }
      seen[num] = true
      issue, err := r.Tracker.GetIssue(ctx, num)
      if errors.Is(err, forges.ErrNotFound) { continue }
      if err != nil {
          errs = append(errs, fmt.Errorf("hint %d: %w", num, err))
          continue
      }
      if !hasLabel(issue, p.InputLabel) { continue }
      if p.OpenOnly && issue.State == "closed" { continue }
      inputs = append(inputs, issue)
  }
  ```
- The rest of `start()` (priority sort, concurrency cap, eligibility, dependencies, lock, rate-limit, `startOne`) is unchanged. The live `hasLabel` check is what keeps a hint honest — a label that was added then removed before the tick fires is filtered out by the same source-of-truth the runner already trusts.
- The `r.stats.inputs[p.InputLabel]` counter still increments off `len(inputs)` so the tick-summary line keeps its existing shape.

Note: the same `Tracker.ListIssuesByLabel(InProcessLabel)` call still drives `finish()` and the other tick-based scans. Removing those is the broader "drop tick-based reconcile" work; #221 takes the start-path slice only, so a single PR is reviewable and revertible without touching the more sensitive finish/escalation paths.

### 5. README updates

Two locations to rewrite:

- The pickup-lag paragraph (lines 614–619 today). Replace with:
  > A fresh `loop/*` label is picked up immediately via a webhook (`issues:labeled`). agentloop no longer scans the forge's labelled-issue search on every tick — webhook delivery is the discovery path. If a webhook delivery is missed (forge outage, agentloop restart, network), redeliver it from the forge UI ("Recent Deliveries → Redeliver" on GitHub/Gitea, "Edit → Test" on GitLab) to trigger pickup. A loop without a registered webhook will not pick up new labels.

- The "Webhooks: skip the wait between ticks" section: drop the phrasing that frames the periodic tick as covering missed webhook deliveries, and add the explicit "Recent Deliveries → Redeliver" recovery procedure. Clarify in the event bullets that `Issues (labeled)` is what drives pickup; the other actions only wake the tick for in-flight reconciliation.

These edits are paired with the code change because the user-facing contract changes: a missed delivery is no longer self-healing on the next tick.

## Tests

### `internal/webhook/webhook_test.go` (extend)

- `TestExtractIssueHintGitHubIssuesLabeled` — `{Number:42, Action:"labeled", Label:"loop/plan"}`.
- `TestExtractIssueHintGitHubPRLabeled` — `pull_request` payload uses top-level `number`.
- `TestExtractIssueHintGiteaLabeled` — same payload shape as GitHub.
- `TestExtractIssueHintGitLabIssueLabeled` — `object_attributes.iid` + diff of `changes.labels`.
- `TestExtractIssueHintGitLabIssueUpdateWithoutLabelChange` — `update` action without a `changes.labels` block → zero hint.
- Negative: action `closed`, action missing, malformed JSON, wrong provider — all return zero `IssueHint`.

### `internal/webui/webhook_test.go` (extend)

- `TestWebhookLabeledDeliveryForwardsHint` — POST a GitHub `issues:labeled` body; assert captured `WebhookWake.Hint.Number` matches the payload and OnWebhook was called once.
- `TestWebhookNonLabeledDeliveryForwardsZeroHint` — POST an `opened` action; assert OnWebhook was called with `Hint.Number == 0`.
- `TestWebhookGitLabLabelUpdateForwardsHint` — GitLab Issue Hook with a labels diff; hint surfaces.

### `internal/loop/loop_test.go` (extend)

Use the existing `fakeTracker` to exercise hint-driven `start()`:

- `TestStartPicksUpHint` — `PickupHints=[42]`, `GetIssue(42)` returns an issue carrying the InputLabel; assert dispatch.
- `TestStartIgnoresHintWhenLabelGone` — `GetIssue(42)` returns an issue without the InputLabel; assert no dispatch (and no error).
- `TestStartIgnoresHintNotFound` — `GetIssue(42)` returns `forges.ErrNotFound`; assert no dispatch and no error.
- `TestStartIgnoresClosedHintWhenOpenOnly` — closed issue + `p.OpenOnly=true`; assert no dispatch.
- `TestStartDeduplicatesRepeatedHints` — `PickupHints=[42,42,42]`; assert `GetIssue` called once and dispatch happens once.
- `TestStartNoHintsNoDispatch` — empty `PickupHints`; assert no `ListIssuesByLabel` call (proves the search path is gone from `start()`) and no dispatch.

### `daemon` wake-closure unit test

A pure unit test of the wake closure: feeding a sequence of `WebhookWake` values into it must (a) accumulate issue numbers into the per-loop pickup map, (b) coalesce on the tick channel, and (c) yield an empty pickup map after the tick worker's atomic swap.

## Risks / open questions

- **Trust boundary**: the parsed issue number is forge-supplied data; we never act on it without a fresh `GetIssue` + `hasLabel` check.
- **No automatic re-sync on startup**: with tick-based reconcile gone, an agentloop that was offline during a label change will not pick up that label until the operator redelivers. The README change makes this explicit. If we later want a startup catch-up, an `agentloop resync <loop> [issue …]` CLI command can drive the same `PickupHints` path without reintroducing periodic search.
- **Other tick-based scans remain**: `finish`, `pollCIGates`, `pollPRFeedback`, `pollAutoMerge`, `notifySupervisor`, `resolveMultiLoop` and `checkCIWorkflows` still call `ListIssuesByLabel`. The maintainer's "drop tick-based reconcile" applies to those too, but they are out of #221's scope so the broader work can be sequenced (e.g. each scan migrated to a webhook-driven hint in its own PR).
- **GitLab `changes.labels` shape**: the field is omitted when no label changed. Parser must treat absence as "no hint", not as "empty label".
- **Callback signature change**: `serve.go` is unaffected (no callback), `daemon.go` and the tests need to update; a small mechanical change.
