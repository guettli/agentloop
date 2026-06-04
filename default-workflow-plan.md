# Default workflow — design plan

What should agentloop's *default workflow* — the one `agentloop init` scaffolds
and the README recommends — look like? This document captures the current
shape, names the open question, and proposes a decision. It is a plan, not yet
implemented.

## Question (from the maintainer)

Issue #42 ("Default Workflow", body: "Do plan") asks for a design plan for
the default workflow. The repo already scaffolds three prompts (`plan`,
`code`, `merge`) and the README describes them, so the real question is the
*route* an issue takes through those prompts:

1. How many human gates does the default workflow have between filing the
   issue and a merged PR?
2. Is `plan → code` automatic (the plan agent hands off without human
   review), or is it human-gated (the README's current stance)?
3. Should `agentloop init` keep scaffolding all three prompts, or pick a
   minimal default (e.g. `code` only) and leave `plan` / `merge` as opt-in?

## Background: what exists today

The init scaffold ([init.go](init.go)) writes three prompt files:

| Prompt | InputLabel    | OutputLabel       | Concurrency | Routes               |
|--------|---------------|-------------------|-------------|----------------------|
| plan   | `loop/plan`   | `loop/plan-done`  | 3           | (none — terminal)    |
| code   | `loop/code`   | `loop/code-done`  | 1           | `merge: loop/merge`  |
| merge  | `loop/merge`  | `loop/merge-done` | 1           | `escalate: NeedSupervisor` |

The route an issue takes today:

```
human adds loop/plan
   │
   ▼
loop/plan ── plan agent ──► loop/plan-done   ← human gate: review the plan
                                │
                                ▼
                       human adds loop/code
                                │
                                ▼
loop/code ── code agent ──► (emits `<!-- loop-route: merge -->`)
                                │
                                ▼
                            loop/merge ── merge agent ──► loop/merge-done
```

So there are **two** human gates: one before the plan runs (the human files
the issue and labels it `loop/plan`), and one between plan and code (the human
reviews the plan and labels it `loop/code`). After `loop/code` the workflow
runs to completion without human input — `code` auto-routes to `merge`, and
`merge` only stops at a human if it has to escalate.

The README's "Auto-merge is opt-in per repo" section already documents how to
turn the second auto-step off by deleting `merge.md`; there is no current
documentation of how to turn the *first* auto-step (plan → code) on.

## Decisions

### 1. Keep the human gate between plan and code

Default stays: `plan` does **not** auto-route to `code`. Reasons:

- The whole point of running `plan` first is to give a human something to
  review before the agent edits the repo. Auto-routing throws that gate away.
- The maintainer already has the inverse knob (delete `merge.md`) for users
  who want fewer auto-steps. Symmetry argues against adding a knob in the
  other direction unless someone asks for it.
- Users who want plan→code automation can already get it with the existing
  routing mechanism: add `routes: { code: loop/code }` to their forked
  `plan.md` and instruct the agent to emit `<!-- loop-route: code -->`. No
  agentloop change needed.

### 2. Keep the `code → merge` auto-route as the default

Default stays: `code.md` declares `routes: { merge: loop/merge }` and tells
the agent to emit `<!-- loop-route: merge -->`. Reasons:

- Once code is written and reviewed, getting CI green and merging is
  mechanical — the right step to automate.
- The README already documents the opt-out (delete `merge.md`, drop the
  `routes:` entry). The doc and the code agree.

### 3. Keep `agentloop init` scaffolding all three prompts

Default stays: `init` writes `plan.md`, `code.md`, `merge.md`. Reasons:

- The three-prompt scaffold is the workflow the README's examples assume; an
  init that produced a different shape would diverge from the docs.
- Deleting a file is easier than authoring one. A user who wants
  code-only can remove `plan.md` and `merge.md` (and the route entry); a user
  who started with code-only would have to write the other two from scratch.

### 4. Document the default workflow as one named diagram in the README

The README today describes the workflow piecemeal across "Loop", "Label state
machine", "Example: plan, code and merge prompts" and "Auto-merge is opt-in
per repo". A new short section — "Default workflow" — would collect the
diagram above in one place and link out to the existing detail sections. This
is documentation only; no code change.

## Out of scope (explicitly not now)

- Adding a built-in `plan → code` auto-route (users can already get this via
  the routing mechanism if they want it).
- A configuration flag for "which scaffold variant" (`--scaffold=minimal`,
  etc.). Premature until someone asks.
- Changing the default concurrency / timeout values of the three prompts.

## Implementation steps (when we build it)

1. Add a short "Default workflow" section to [README.md](README.md) with the
   diagram above and a one-sentence pointer to "Auto-merge is opt-in per
   repo" for the opt-out.
2. Cross-link from the "Example: plan, code and merge prompts" section so a
   reader can find the diagram from either entry point.

No Go changes: the default workflow this plan endorses is the one the code
already scaffolds.
