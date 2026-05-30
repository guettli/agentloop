# Success signal — design plan

When should agentloop consider an agent run **successful** and move the issue
to the prompt's OutputLabel? Today the bar is too low: any terminal stop reason
from acpx (other than an explicit JSON-RPC error) counts as success, so a run
that hit the token cap or that the agent refused still lands in
`loop/code-done`. This document proposes a tighter rule using a signal acpx
already provides.

## Question (from the maintainer)

> A coding prompt's contract is "open a PR", but agentloop never checks one was
> created. An agent that ends its turn cleanly without opening a PR (ran out of
> budget, decided no change was needed, or silently failed to push) still lands
> in `loop/code-done`, looking done. — A PR is not strictly needed. Can acpx
> detect if an agent session was successful? If yes, use that signal.

## Background: what exists today

- The agent is launched via `acpx --format json ...`; its NDJSON output is
  captured to `run-XXXX/output.json` (see [internal/agent/agent.go](internal/agent/agent.go)).
- `agent.ParseResult` ([internal/agent/result.go](internal/agent/result.go))
  reads that file and produces `Result{Success, StopReason, ErrorMessage, Text}`.
  The current success rule is:

  ```go
  res.Success = sawResult && res.ErrorMessage == ""
  ```

  where `sawResult` is "the terminal `session/prompt` reply was seen with a
  non-empty `stopReason`". The actual *value* of `stopReason` is captured but
  never used to gate success.
- `loop.finishOne` ([internal/loop/loop.go](internal/loop/loop.go)) then routes
  the run: `res.Success == true` ⇒ move to OutputLabel; otherwise ⇒
  `NeedSupervisor`.

So acpx's signal *is* parsed end-to-end — we just discard the discriminator.

## What acpx tells us

The Agent Client Protocol defines `StopReason` as a closed enum (see the
schema shipped with acpx 0.10.0 / @agentclientprotocol/sdk):

| `stopReason`        | ACP meaning                                                   | Treat as success? |
|---------------------|---------------------------------------------------------------|-------------------|
| `end_turn`          | The turn ended successfully.                                  | **Yes**           |
| `max_tokens`        | Hit the model's maximum token budget mid-turn.                | No (truncated)    |
| `max_turn_requests` | Hit acpx's `--max-turns` cap mid-turn.                        | No (truncated)    |
| `refusal`           | The agent refused to continue.                                | No (failed)       |
| `cancelled`         | The client sent `session/cancel`. agentloop never sends this. | No (incomplete)   |

(`session/prompt` responses with a JSON-RPC `error` are already routed to
failure today, independently of `stopReason`.)

Anything that is *not* `end_turn` means the turn did not finish on the agent's
own terms — the model stopped because the harness made it stop, or the agent
itself refused. Those are exactly the "ran out of budget" and "silently
failed" cases the issue is worried about.

## Decisions

### 1. Tighten the success rule to `stopReason == "end_turn"`

Change one line in `agent.ParseResult`:

```go
// before
res.Success = sawResult && res.ErrorMessage == ""
// after
res.Success = res.StopReason == "end_turn" && res.ErrorMessage == ""
```

Effects:

- `max_tokens` / `max_turn_requests` / `refusal` / `cancelled` runs no longer
  reach OutputLabel — they flow through `fail` and land in `NeedSupervisor`
  with the existing `failNote` ("agent run ended without success
  (stopReason: …)"), which already prints the offending stopReason and the
  partial agent text. A human re-triggers via the InputLabel as documented.
- Today's happy path is unchanged: every run directory under
  `loop-data/agentloop/issues/*.meta/` carries `stopReason:"end_turn"`, so the
  new rule keeps every historical success a success.

### 2. Do **not** make PR creation a success criterion

The issue notes "a PR is not strictly needed", and there are legitimate coding
runs that intentionally produce no PR (the agent inspects the code and decides
no change is needed, the prompt is a refactor question, etc.). Tying success
to a PR would mis-classify these as failures and is also forge-specific —
contradicting the existing decision in [pr-plan.md](pr-plan.md) §3
("agentloop does not parse or verify the PR").

acpx's `stopReason` is the right layer for "did the session complete cleanly?".
"Did the agent do the right thing?" is a question for the human reviewing the
OutputLabel comment / PR, not for agentloop.

### 3. Keep `acpx --max-turns` un-set by default

`max_turn_requests` is the stopReason that would otherwise be the most common
silent truncation. acpx only emits it when the operator sets `--max-turns` via
the `acpx-config` `globalArgs` / `execArgs`. The example
[acpx-config](example/loop/agentloop/acpx-config) does not set it, so the
existing behaviour is preserved. We document in the README that setting
`--max-turns` will route hit-the-cap runs to `NeedSupervisor` — which is the
correct outcome, but worth flagging so the operator is not surprised.

## Out of scope (explicitly not now)

- Inspecting the clone after a run (e.g. "was a branch pushed?", "is there an
  open PR referencing this issue?"). The plan above gets us most of the way
  without a forge query or git inspection.
- A configurable allow-list of stopReasons per prompt. Until we have a concrete
  case where `max_tokens` should be considered success, the rule stays a
  single constant.
- Re-using `NeedSupervisor` for "needs more budget" vs "hard failure". The
  failNote already prints the stopReason, which is enough to triage by eye.

## Implementation steps (when we build it)

1. Tighten `agent.ParseResult` to `res.StopReason == "end_turn" && res.ErrorMessage == ""`.
2. Add result-parser tests for each non-`end_turn` stopReason
   (`max_tokens`, `max_turn_requests`, `refusal`, `cancelled`) asserting
   `Success == false` and that `StopReason` is preserved for the failNote.
3. Update the README "Loop" / "Failure handling" sections to spell out the new
   rule and call out the `--max-turns` interaction.
4. Run `./run task check`.
