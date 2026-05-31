# Sharing an agent session across cron ticks — design plan

This document answers the question raised in issue #26 ("Why are sessions not
shared? After implementation create a plan how to do that.") and lays out a
concrete approach. It is a plan, not yet implemented.

## Why sessions are not shared today

The two boundaries are different processes:

1. **The cron tick is a fresh `./agentloop` process.** Cron starts the binary,
   it reads the forge state, starts/finishes agents, and exits. No in-process
   state survives between ticks — anything we need next tick has to live in a
   file under `loop-data/REPO/issues/NNNN.meta/`.
2. **Each agent run is a fresh `acpx … exec` process.** `internal/agent`
   launches acpx with `Setsid` so it survives the cron process exiting; the
   agent runs one ACP turn and exits. Its in-memory session is gone with the
   process.

Concretely:

- The acpx subcommand we use is `<agent> exec`, documented as *"one-shot
  prompt without saved session"*. So even within one cron tick a sequence of
  ticks is not just one process — it is N independent processes, each
  starting from a blank session.
- A label move (e.g. routing via the change in this PR) is the only signal
  the next tick has. The next acpx run reads only the prompt file and the
  issue body. The previous run's reasoning, scratch state, tool call history
  and (for code prompts) any modified-but-unstaged worktree state are gone.

So "no shared session" is a direct consequence of the two-process-boundary
model: a fresh `agentloop` calls a fresh `acpx exec`. Nothing carries state
forward unless we deliberately persist it.

## What acpx already offers

acpx (0.10.0, in the dev shell) ships with a real persistent-session model
that we currently do not touch:

| Command                                | Purpose                                |
|----------------------------------------|----------------------------------------|
| `acpx <agent> exec`                    | One-shot, no saved session (today)     |
| `acpx <agent> prompt [-s <name>]`      | One turn against a saved session       |
| `acpx <agent> sessions new   [-s …]`   | Create a session for the current cwd   |
| `acpx <agent> sessions ensure [-s …]`  | Reattach or create                     |
| `acpx <agent> sessions close [name]`   | Tear down                              |
| `acpx <agent> sessions export/import`  | Portable archive                       |
| `acpx <agent> status [-s <name>]`      | Inspect a session's local agent state  |

The session is identified by `<name>` plus the cwd (so the per-issue clone
directory is a natural scoping key). State is held by acpx between calls — we
do not have to invent storage for the transcript ourselves.

## Proposed design

Three changes, each independently useful, in increasing order of scope.

### 1. Opt-in persistent session per issue

Add a `session: persist` front-matter option to a prompt. When set:

- `agent.StartSpec` builds
  `acpx [GlobalArgs] --format json <Agent> prompt --session loop-NNNN --file <prompt>`
  instead of `… exec …`, where `NNNN` is the issue number (so each issue gets
  its own session, scoped to the clone cwd).
- On the **first** tick that activates the prompt for an issue, agentloop
  calls `acpx <Agent> sessions ensure --session loop-NNNN` once (cheap; idempotent)
  inside the clone directory before starting the prompt run. The session
  metadata file path is recorded under `NNNN.meta/session` for the lock-match
  and cleanup paths to find later.
- On every subsequent tick for the same issue (e.g. after a route handoff
  between prompts of the same loop) the same `--session loop-NNNN` is used, so
  the agent reattaches to the persistent transcript.
- Terminal transitions (`OutputLabel` or `NeedSupervisor`) and the existing
  `cleanup` path additionally call `acpx <Agent> sessions close` to free the
  agent process and disk. A failure here is logged, never fatal (consistent
  with the existing rule: cleanup failures must not flip outcomes).

Opt-in keeps the default behaviour (`exec`, no session) bit-for-bit
unchanged. A prompt that does not declare `session: persist` is unaffected.

### 2. Session-aware locking

The per-issue lock today matches on the unique prompt path
(`acpx … --file <promptPath>` shows up in `/proc/<pid>/cmdline`). With
persistent sessions we want:

- A lock whose **Match** is the session name (`loop-NNNN`) instead of the
  prompt path, because the session outlives any single prompt invocation.
  Either pass the session name on argv so it appears in `/proc/<pid>/cmdline`
  (it already does — `--session loop-NNNN`), or stop matching by argv at all
  for these runs and instead query `acpx <Agent> status --session loop-NNNN`
  (slower but uses acpx's own truth).
- The README's "PID + match string" invariant still holds; we just change the
  match string to the session name.

### 3. Cross-prompt session continuity

Routes (this PR) move an issue between prompts in the same loop. If both the
source and target prompts opt into `session: persist`, the **same** session
name (`loop-NNNN`) is reused: the second prompt's first message arrives at an
agent that already remembers the planning conversation, the files it read,
and any tool-call history.

This is the original "no shared session across steps" cost from the issue.
With (1) and (2) in place, (3) is "do nothing different at the boundary".

## Out of scope

- Sharing a session across **issues** — no use case yet, and would break the
  per-issue isolation that drives lock + clone + meta-dir cleanup.
- Migrating the run-output storage out of `NNNN.meta/run-XXXX/` into
  `~/.acpx/sessions/`. Keeping our own `output.json` per turn means
  `agentloop` is still self-contained for post-mortem inspection.
- Switching to `acpx flow run` (Option B in the original plan). That is a
  larger change — the flow file replaces a prompt file, and the run state
  bundle replaces the per-prompt label triple. Persistent sessions (this
  plan) are the smaller step that unlocks "checkpoints across ticks" without
  changing the surface AgentLoop presents to its operators.

## Implementation order

1. Add a `Session` field to `config.Prompt` (`"" | "persist"`). Strict YAML.
2. Teach `agent.StartSpec.args()` to switch between `exec --file` and
   `prompt --session <name> --file` based on `Session`, with the session name
   derived from the issue number.
3. Wrap `acpx <Agent> sessions ensure --session <name>` in
   `internal/agent` and call it from `loop.startOne` before launching the
   run.
4. Wire `sessions close` into `loop.cleanup` (and `loop.fail` indirectly via
   cleanup) for sessions, behind the same opt-in.
5. Update the lock match string for persistent runs to the session name.
6. End-to-end test using a stubbed acpx that records the argv to confirm the
   session name is reused across two `Run()` calls for the same issue.

Each step is testable in isolation, so we land them as separate small
commits.
