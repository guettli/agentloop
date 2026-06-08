## Goal

Replace fixed-interval polling with **forge webhooks** as the primary trigger. Keep a once-per-hour safety tick and the existing tick-on-start. Webhooks only apply to long-lived modes (`daemon`, `scheduler`); the `cron` subcommand stays as-is.

## Design

A webhook never decides *what* to do — it just wakes the tick loop. The tick already reconciles every issue against the forge, so a webhook is a debounced "run a tick soon" signal. The state machine stays the single source of truth; missed/duplicate events are harmless.

### Wake channel and coalescing

`daemon.go` already uses `tickChan chan struct{}` of capacity 1 (non-blocking sends drop when a tick is queued). Reuse it: webhooks call `wake()` which does `select { case tickChan <- struct{}{}: default: }`. While a tick runs, additional arrivals collapse into at most one queued follow-up tick. A burst of 50 label moves causes at most two ticks total.

### Webhook endpoint

Add to `internal/webui/server.go`:

```go
s.mux.HandleFunc("POST /webhooks/{loop}", s.handleWebhook)
```

Mounted on the existing Web UI server so `daemon` already exposes it. `serve` (read-only) returns 503 from `/webhooks/*` since it has no tick loop.

Per-request flow:
1. Look up loop by `{loop}` path param via existing `Data.FindLoop`; 404 if unknown.
2. Read body once (`io.ReadAll`, capped at 1 MiB).
3. Verify signature with the loop's webhook secret; 401 on mismatch or when secret is unset.
4. Classify the event from headers; drop irrelevant events with 204.
5. Sanity-check the webhook's repo full-name against the loop's configured `RepoURL`; 400 on mismatch (prevents a misconfigured hook from poking the wrong loop).
6. Call the wake callback; respond 202.

Wake callback is a new field on `webui.Config`:

```go
type Config struct {
    // ...existing fields...
    OnWebhook func(loopName string) // nil = read-only serve, handler returns 503
}
```

`daemon` supplies a closure that does the non-blocking `tickChan` send. `serve` leaves it nil.

### Forge handling

All three supported forges sign with HMAC-SHA256 over the raw body, but headers differ:

| Forge | Signature header | Event header |
|---|---|---|
| GitHub | `X-Hub-Signature-256: sha256=<hex>` | `X-GitHub-Event` |
| Gitea / Forgejo | `X-Gitea-Signature: <hex>` | `X-Gitea-Event` |
| GitLab | `X-Gitlab-Token: <secret>` (plain compare, constant-time) | `X-Gitlab-Event` |

New package `internal/webhook` with:
- `Detect(r *http.Request) (provider, event string)`
- `Verify(provider, secret string, body []byte, r *http.Request) error`
- `RepoFullName(provider string, body []byte) (string, error)` (parses just `repository.full_name` / `project.path_with_namespace`)

All comparisons use `hmac.Equal` / `subtle.ConstantTimeCompare`.

### Relevant events (else dropped with 204)

| Event (canonical) | GH | Gitea | GitLab |
|---|---|---|---|
| Issue labeled/unlabeled/edited | `issues` (action: labeled/unlabeled/edited) | `issues` | `Issue Hook` |
| Issue comment created | `issue_comment` | `issue_comment` | `Note Hook` (issue) |
| PR/MR opened, synchronised, labeled, closed, merged | `pull_request` | `pull_request` | `Merge Request Hook` |
| CI status / check completed | `check_run`, `check_suite`, `status`, `workflow_run` | `status`, `check_run` | `Pipeline Hook` |
| Hook ping (always accept, no wake) | `ping` | `ping` | n/a |

`ping` returns 200 without waking so the forge's "test delivery" button confirms wiring. Push, watch, fork, etc. are silently dropped.

### Config

Extend `internal/config/config.go` YAML:

```yaml
webhookSecret: "deadbeef..."                # optional inline (≥ 16 chars)
webhookSecretEnv: "AGENTLOOP_FOO_SECRET"    # optional env-var lookup
```

Validation: at most one of the two may be set. When neither is set, `/webhooks/{loop}` returns 401 — we refuse to wake on unauthenticated POSTs. Resolved value lives on `config.LoopConfig.WebhookSecret` (string). Loop configs are re-read each tick, so edits propagate to the next webhook.

### Tick cadence

- `daemon.go`: change `--interval` default from `5m` to `1h`. Tick-on-start (`tickChan <- struct{}{}` before the ticker goroutine) is preserved.
- `scheduler.go`: change `defaultSchedulerInterval` from `5 * time.Minute` to `1 * time.Hour`.
- `cron.go`: unchanged — each tick is a fresh process, webhooks are not relevant.

The hourly fallback still covers: cooldown expiry, idle-alert window, CI gate when a provider doesn't deliver webhooks, missed/dropped events, label edits made before the hook was configured.

### Forge setup

agentloop does **not** auto-install hooks (needs repo-admin scope and a delete strategy). Add subcommand `agentloop webhook-info <loop>` printing the URL, secret, content type, and the event list to tick in the forge UI. README gains a short "Webhooks" section.

## Files

| Change | File |
|---|---|
| Signature + event detection | new `internal/webhook/webhook.go` + `webhook_test.go` |
| HTTP handler | `internal/webui/server.go` (route + `handleWebhook`) |
| Wake callback wiring | `internal/webui/server.go` (`Config.OnWebhook` field) |
| Config field | `internal/config/config.go` (`WebhookSecret`, `WebhookSecretEnv` YAML; `LoopConfig.WebhookSecret` resolved) |
| Daemon wake + interval | `daemon.go` (build `OnWebhook` closure, default `--interval` → `1h`) |
| `serve` unaffected | `serve.go` passes `OnWebhook: nil` |
| Operator helper | new `webhook.go` (`agentloop webhook-info <loop>` subcommand), registered in `main.go` |
| Scheduler interval | `scheduler.go` (`defaultSchedulerInterval = 1 * time.Hour`) |
| Docs | `README.md`: "Webhooks" section + updated `daemon` flag docs; `KUBERNETES.md`: note webhook delivery is not yet wired in scheduler mode |

## Tests

- `internal/webhook` table tests: signature valid / wrong secret / missing header / body tampering, per provider; ping detection; `RepoFullName` parsing.
- `internal/webui` handler tests with `httptest`:
  - 404 unknown loop, 401 bad signature, 401 when secret unset, 400 on repo mismatch, 200 on `ping` (no wake), 204 on irrelevant event, 202 on relevant event with `OnWebhook` called exactly once.
- `daemon` test: feed two webhooks while a fake `runAll` is in progress; assert at most one follow-up tick fires.
- Config test: `WebhookSecret` + `WebhookSecretEnv` mutually exclusive; env-var resolution.

## Out of scope

- Smart per-event routing — "wake → reconcile" is the whole point; finer filtering is premature.
- Auto-installing hooks via the forge API.
- Webhook delivery in `scheduler` (K8s) — needs a Service plus leader-aware forwarding; track as a follow-up issue.
- Bitbucket support (the existing `tracker` package does not wire it either).
- Replacing the global / per-issue locks — webhook arrival just queues a tick; existing locking serialises it.
