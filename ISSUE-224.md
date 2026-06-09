I have enough context to write the plan now.

# Implementation plan

## Goals
1. Let each prompt's front-matter pick the acpx model (`--model <id>`), so a planning prompt can run on a cheaper/smaller model than a code/merge prompt.
2. Parse the per-run USD cost out of acpx's JSON stream and surface it in the comment posted to the issue *and* in the per-issue runs table.

## 1. Per-prompt model selection

### `internal/config/prompt.go`
- Add `Model string` to `Prompt` (godoc: "Optional acpx model id, appended as `--model <id>` to the loop's `PromptArgs` for this prompt only. Empty means use the loop-wide acpx-config as-is.").
- Add `Model string \`yaml:"model"\`` to `frontMatter`; copy it into `Prompt.Model` in `parsePrompt`. No further validation — acpx rejects unknown ids itself.

### `internal/loop/loop.go`
- Add a small helper:
  ```go
  func acpxConfigFor(base *agent.Config, p *config.Prompt) *agent.Config
  ```
  Returns a shallow copy with `--model <p.Model>` appended to `PromptArgs` when `p.Model != ""`; returns `base` unchanged otherwise. Implemented as a free function (no Runner state) so tests don't need a Runner.
- Replace every `Config: r.Acpx` in `StartSpec{}` literals with `Config: acpxConfigFor(r.Acpx, p)`. Call sites: `relaunchForCrashRestart`, `maybeRedoForUpdate`, `relaunchForCIFix`, `forwardPRFeedback`, `startOne`, and the auto-merge relaunch in `internal/loop/automerge.go`. Each of these already has the prompt in scope.
- Loop-wide ambiguity guard in `loop.New` (or wherever prompts are aggregated): if `r.Acpx.PromptArgs` already contains `--model` *and* any prompt sets `Model`, fail at startup with a clear message ("prompt %q sets `model:` but acpx-config promptArgs also declares --model; remove one"). Keeps the precedence rule explicit.

### Tests
- `prompt_test.go`: front-matter `model: sonnet` parses to `Prompt.Model == "sonnet"`; round-trip with unknown field still errors (KnownFields=true still applies).
- A new `acpx_config_for_test.go` (or fold into `loop_test.go`): with `Prompt.Model="sonnet"` the returned Config's `PromptArgs` ends with `--model sonnet`; empty Model returns the base pointer unchanged.
- `loop.New` startup test: `PromptArgs: [--model, x]` + a prompt with `Model: y` returns an error.

## 2. Per-run cost reporting

### `internal/agent/result.go` — parse cost + cache tokens
acpx emits cost in `session/update` notifications of kind `usage_update`:
```
"update":{"sessionUpdate":"usage_update","used":24279,"size":1000000,
         "cost":{"amount":0.0572005,"currency":"USD"}}
```
and richer usage in the terminal result:
```
"result":{"stopReason":"end_turn","usage":{
  "inputTokens":6,"outputTokens":6,
  "cachedReadTokens":16547,"cachedWriteTokens":7720,"totalTokens":24279}}
```
Steps:
- Extend `Result` with:
  - `Cost float64`
  - `Currency string`
  - `CachedReadTokens int`
  - `CachedWriteTokens int`
  - `TotalTokens int`
- Extend `rpcMsg`:
  - Under `params.update`, add a sibling `Cost *struct{ Amount float64; Currency string }`.
  - Under `result.usage`, add `CachedReadTokens`, `CachedWriteTokens`, `TotalTokens`.
- In `ParseResult`'s scan loop:
  - When `sessionUpdate == "usage_update"` and `update.Cost != nil`, overwrite `res.Cost` / `res.Currency` (last write wins — acpx emits a running total; the last one is the final cost for the prompt).
  - When the terminal result with non-empty `StopReason` carries `Usage`, also copy the three cache/total token fields.
- Default `Currency` to `"USD"` only if a non-zero `Cost` was seen but `Currency` was empty (defensive — current acpx always sets it).

### Tests
- `result_test.go`: a fixture NDJSON containing two `usage_update` cost notifications (rising 0.01 → 0.057) followed by a terminal result with `cachedReadTokens`/`cachedWriteTokens`/`totalTokens`. Assert the parsed `Result` carries the *last* cost, plus all four numeric fields.
- Backward-compat test: a stream with no cost messages and no cache fields parses to `Cost==0`, `Currency==""`, and existing tests still pass.

## 3. Persist + render cost

### `internal/loop/summary.go`
- Extend `runStats` with `Cost float64 \`json:"cost"\`` and `Currency string \`json:"currency"\``.
- Extend `runSummary` with `Cost float64`, `Currency string`, `HasCost bool` (mirrors `HasTokens`).
- In `writeRunStats`, copy `res.Cost` / `res.Currency` through.
- In `collectRuns`, set `HasCost = stats.Cost > 0`.
- In `renderSummarySection`, add a `Cost` column to the markdown table; render `$0.0572` (4 decimal places, currency suffix only when not USD) or `—` when absent. Header becomes:
  ```
  | # | Started (UTC) | Ended (UTC) | Status | Tokens in | Tokens out | Cost |
  ```

### Tests
- `summary_test.go`: a `runStats` with Cost=0.0572 / Currency=USD renders the new column; absent cost renders `—`. Old run-stats.json (no `cost`/`currency` keys) still decodes (json.Unmarshal tolerates missing fields).

## 4. Comment footer

### `internal/loop/loop.go` — `runFooter`
- Change signature to `runFooter(cfg *agent.Config, p *config.Prompt, res agent.Result) string`.
- Body becomes a `parts := []string{"agent: " + cfg.Agent}` builder appending in order:
  - `model: <p.Model>` if non-empty
  - `account: <cfg.Account>` if set (unchanged)
  - `cost: $0.0572 USD` if `res.Cost > 0` (omit "USD" suffix for the default currency to stay terse; keep the `$` sign)
  - `tokens in/out: 6/6` if either token count > 0
- `postResult` and `holdForCI` already call `runFooter(r.Acpx)`; update both call sites to pass `p` and `res`. (`holdForCI` already has `res` in scope; `postResult` needs a new `res agent.Result` parameter, threaded from its two callers in `finishOne` and `holdForCI`.)

### Tests
- Update `TestRunFooter` table to cover: model-only, cost-only, full combination. Existing "agent only" and "agent + account" cases stay.
- Update the `postResult` plumbing tests so they pass a populated `agent.Result`.

## 5. Documentation

- `example/loop/agentloop/acpx-config`: keep the existing commented-out `# promptArgs: [--model, sonnet]`; add a separate comment block explaining that prompts may override per-prompt via `model:` in front-matter.
- Add `model:` to one example prompt (e.g. the plan prompt under `internal/config/defaults`, if shipped, or the example loop's plan prompt) showing `model: sonnet` so the plan stage cost-saves by default.
- README "Loop" section: short note on per-prompt model override and the cost line in the result footer / runs table.

## 6. Out of scope (call out in PR description)

- No budget caps, no per-loop cost aggregation, no UI dashboard — those are follow-ups once the data is being recorded.
- Cost is reported as parsed; no currency conversion or rate-card validation.
- `model:` is a free-form string passed verbatim; we do not enforce that the operator's chosen agent (claude/codex/etc.) actually supports the requested id.
