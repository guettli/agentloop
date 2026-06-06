# Merge conflicts and CI failures — design plan

The merge prompt today asks the agent to *poll* CI inside its session: it
runs, optionally rebases, then sits in a loop checking the PR's CI status
until a deadline (the prompt's `timeout`). This conflates two responsibilities
that should live in different places:

- **What** the next action is (rebase / fix / final merge) — the agent.
- **When** to take it (CI has finished, branch is behind, …) — the loop.

This document proposes a single change to the merge prompt and a small,
reusable knob on the CI gate so the agent only ever does *one* thing per
invocation and the loop owns "is CI still running?".

## Question (from the maintainer)

> When a PR has a merge conflict, or CI failed, I want better handling of
> that by agentloop. Agents should not wait. They should do one thing, like
> `git push` or restart CI, then terminate. The next tick should check if CI
> is still running. If still running, requeue. Try to keep prompts simple.

## What exists today

- `internal/loop/loop.go` already has a CI gate (`ciGateLabel`,
  `pollCIGateOne`, `relaunchForCIFix`): on a coding prompt's successful run
  the issue is held in the gate label and the loop polls forge CI on every
  tick. **Pending** waits, **failure** resumes the same acpx session against
  a CI-fix prompt, **success** advances the issue to `OutputLabel` and
  cleans up.
- The default merge prompt (`internal/config/defaults/merge.md`) does **not**
  use the gate. It contains the line
  *"If checks are still running, wait for them to finish (poll
  periodically)"*, so the agent eats its `timeout` budget waiting and the
  watchdog escalates a long CI to `NeedSupervisor`.
- `clone.SyncBranch` already escalates a sync conflict (merging the base
  branch into the PR branch failed) to `NeedSupervisor` — see README
  *"Restart after a mid-run crash"*.

So the CI gate plumbing is mostly there; only the merge prompt and the
"what happens on CI pass" decision need to change.

## Decisions

### 1. The merge prompt does **one** thing per run

Replace the merge prompt with a single-action contract. On each invocation
the agent inspects the PR and takes the highest-priority pending action:

| State of the PR                                  | Action                              | Marker        |
|--------------------------------------------------|-------------------------------------|---------------|
| Branch behind base                               | Rebase + force-push, exit           | *(none)*      |
| CI failing                                       | Read failure, fix, commit, push     | *(none)*      |
| CI green and branch up-to-date                   | Merge the PR                        | `merged`      |
| Rebase conflict / can't fix / commits not by bot | Escalate                            | `escalate`    |

The agent never waits, never polls, never sleeps. After its single action
it exits. The next tick re-runs the same prompt (under the same session, so
the agent's context survives) and re-inspects the PR.

Concretely the merge prompt loses the "poll periodically" instruction and
the "loop until done" cadence; the prompt body becomes a short checklist
keyed off PR state.

### 2. The merge prompt opts in to the CI gate, with a re-trigger on CI pass

The merge prompt declares `ciGateLabel: loop/merge-ci-pending`. After a
successful single-action run with no explicit marker, the issue moves into
the gate and the loop polls forge CI each tick (the existing mechanism).

CI status routes:

- **Pending** — wait until the next tick (today's behaviour).
- **Failure** — resume the agent with the existing CI-fix relaunch path
  (today's behaviour). The agent's next action will most likely be "fix
  CI" or "rebase if base moved during CI".
- **Success** — **re-trigger the merge prompt instead of advancing**, so
  the agent gets one more chance to perform the actual `git merge` / PR
  merge. This is the new `ciPassLabel` knob (see §3).

When the agent emits `<!-- loop-route: merged -->` after performing the
final merge it bypasses the gate entirely and the issue advances to the
prompt's `OutputLabel` (`loop/merge-done`). This is the only branch that
leaves the merge state cleanly.

### 3. New prompt knob: `ciPassLabel`

Add a single new front-matter field:

```yaml
ciPassLabel: loop/merge   # default empty
```

Semantics in `pollCIGateOne`:

- empty (today's default) — CI pass advances the issue to `OutputLabel` and
  the per-issue clone + session are torn down. **Existing coding-prompt
  behaviour is unchanged.**
- non-empty — CI pass moves the issue to `ciPassLabel` (an `InputLabel` of
  *some* prompt in the loop, typically this prompt itself), and the
  per-issue clone + session are **kept**. The next tick picks the issue up
  under that input label and launches the agent again. Because session
  reuse is already wired (the per-issue session name is stable), the
  resumed agent retains its prior reasoning.

This is a strict superset of today: the field is optional, defaults to
"advance", and only the merge prompt opts in.

Validation (config-load time):

- Must start with the `loop/` namespace.
- Must be an `InputLabel` of some prompt in the same loop (the loop's
  managed-label set) — agentloop only creates labels it knows about.

### 4. Skip the gate when the agent emitted an explicit route

`finishOne` currently holds for the gate whenever the resolved target
equals `OutputLabel`. With the merge prompt, the agent will emit a
`merged` marker after the final merge; that marker must route the issue
out of the merge state without re-entering the gate.

Change one line in `finishOne`: hold for the gate only when the agent
emitted **no** marker (`res.Route == ""`). An explicit marker is always a
deliberate handoff and bypasses the gate. This is a no-op for the existing
coding-prompt usage (the code prompt's success path emits no marker today,
or emits `merge` which routes off `OutputLabel`).

### 5. Merge conflicts (sync-branch failure) — stay with the existing escalation

`clone.SyncBranch` already escalates a sync failure to `NeedSupervisor`
without burning a restart slot. We deliberately do **not** add a "fix the
merge conflict" prompt in this change: conflicts between the PR branch
and base usually need human judgement, and the cost of a wrong auto-fix
(force-pushing over hand-resolved commits) is much higher than the cost
of an extra notification.

If we ever want to attempt an auto-resolve, the right place to plug it
in is symmetric with the CI-fix relaunch: a new "merge-fix" prompt that
resumes the same session with the conflict markers as context. That is
out of scope here and noted as future work.

## Effects of the change

- The merge agent runs many times per PR (one per tick after a state
  change). Each run is short, well inside the prompt's `timeout`.
- The watchdog stops killing merge agents for "waited too long". The
  long-wait state is now `loop/merge-ci-pending`, which has no agent
  running and so no timeout against it.
- The per-issue rate-limit (10 starts/hour by default) is the natural
  backpressure: a PR that flips between rebase / CI-fail / CI-pass many
  times in an hour will eventually hit the limit and the issue is moved
  to `NeedSupervisor` — which is the correct outcome for a flapping PR.
- The CI gate's `MaxCIFixes` budget continues to bound how many times the
  same session may be resumed for a CI failure. CI-pass re-triggers count
  against the per-issue rate-limit (a new "start"), not against
  `MaxCIFixes` — they are a different failure mode.

## Out of scope

- Replacing the sync-branch escalation with an auto-resolve agent (see
  §5).
- Re-using `ciPassLabel` to advance to a different prompt entirely (e.g.
  a separate "post-merge announce" prompt). Today's design simply moves
  the issue back into the same prompt; cross-prompt handoff already
  exists via `routes:` for successful runs.
- Per-state agent prompts ("CI failed, here is the log"). The current
  CI-fix relaunch already does this; we leave its prompt body unchanged.

## Implementation steps

1. Add `CIPassLabel` to `config.Prompt` (and to the `frontMatter` struct
   in `internal/config/prompt.go`); validate it at config load.
2. In `internal/loop/loop.go` `pollCIGateOne`, route the `Success` branch
   to `p.CIPassLabel` when set, and skip `r.cleanup(...)` in that case so
   the clone and session survive for the re-run.
3. In `finishOne`, change the gate-hold guard from
   `target == p.OutputLabel` to `res.Route == "" && target == p.OutputLabel`
   so an explicit marker bypasses the gate.
4. Update `internal/config/defaults/merge.md` and
   `example/loop/agentloop/prompts/merge.md`:
    - Add `ciGateLabel: loop/merge-ci-pending` and
      `ciPassLabel: loop/merge`.
    - Add `merged: loop/merge-done` to `routes:`.
    - Rewrite the body as a single-action checklist; remove the polling
      instruction.
5. Tests:
    - `pollCIGateOne` with `CIPassLabel` set — Success branch must move to
      `CIPassLabel` and not call `cleanup`.
    - `finishOne` with an explicit marker — gate must be bypassed even
      when the target equals `OutputLabel`.
    - Config parser: `ciPassLabel` parses, validates and rejects values
      outside the loop's managed labels.
6. README "CI gate" section: document `ciPassLabel` and the merge prompt's
   single-action shape.
7. `./run task check`.
