# PR handling — design plan

How should an agentloop coding agent hand off a pull request? This document
answers the open questions and proposes a concrete, minimal design. It is a
plan, not yet implemented; the "Decisions" section is what we intend to build.

## Questions (from the maintainer)

1. How should PRs be handed off? Should this be part of the prompt?
2. Should the agent use the `forge` CLI to create the PR for the issue?
3. We need some templating — the prompt should be able to include the issue
   link (and number, title, …).

## Background: what exists today

- `agent.RenderPrompt` ([internal/agent/agent.go](internal/agent/agent.go))
  combines the prompt body with a **fixed** trailer:

  ```text
  <prompt body>

  ---

  # Issue #<N>: <title>

  URL: <url>

  <body>
  ```

  So the issue number, title, URL and body are *always* appended after the
  prompt. There is no way for a prompt author to control placement, and no
  field-level templating.

- A coding prompt (see [example/loop/agentloop/prompts/code.md](example/loop/agentloop/prompts/code.md))
  already tells the agent in prose to "open a pull request that references the
  issue". The agent does this with **its own tools** — agentloop does not create
  the PR. agentloop only ever moves labels and posts the agent's final message
  as a comment (README "Loop", for-each-2).

- `forge` (the CLI bundled in the dev shell, see [flake.nix](flake.nix)) supports
  `forge pr create --title --body --base --head --label …` across
  GitHub/GitLab/Gitea/Forgejo/Bitbucket, and authenticates from the same tokens
  agentloop uses. So a single `forge pr create` works regardless of forge type.

## Decisions

### 1. PR creation stays the agent's job, via `forge`

agentloop will **not** grow a "create PR" step. Reasons:

- It keeps agentloop's trust/role boundary clean: agentloop drives labels and
  comments; the agent does the work (code + PR) inside its clone.
- The agent already has a clean checkout on the head branch and knows what it
  changed; it is the right actor to write the branch, commit, and open the PR
  with a meaningful title/body.
- `forge` is forge-agnostic, so the *same prompt* works on GitHub/GitLab/Gitea.

The coding prompt instructs the agent to use `forge`. Concretely the prompt
will say (example, to live in `code.md`):

```text
When your change is ready:
1. Create a branch: agentloop/issue-{{.Number}}
2. Commit your work with a clear message.
3. Push the branch and open a PR with forge:

   forge pr create \
     --base {{.HeadBranch}} \
     --head agentloop/issue-{{.Number}} \
     --title "<concise title>" \
     --body "Fixes #{{.Number}}\n\n<what changed and why>"

The PR body MUST reference the issue (e.g. "Fixes #{{.Number}}") so the tracker
links them.
```

`forge` is on PATH inside the agent process because acpx is launched from the
dev-shell environment (the same environment `./run` provides). We will document
this requirement (forge must be installed/on PATH for coding prompts).

### 2. Prompt templating with Go `text/template`

Replace the fixed trailer in `RenderPrompt` with Go `text/template` executed
against an issue context struct. The prompt body becomes a template; if it
contains no template actions it renders unchanged (back-compatible), so existing
plain-text prompts keep working.

Template data (`agent.Issue`, already mostly present):

| Field             | Example                                   |
|-------------------|-------------------------------------------|
| `{{.Number}}`     | `42`                                      |
| `{{.Title}}`      | `Fix the typo in README`                  |
| `{{.URL}}`        | `https://github.com/owner/repo/issues/42` |
| `{{.Body}}`       | the issue description                     |
| `{{.RepoURL}}`    | `https://github.com/owner/repo`           |
| `{{.HeadBranch}}` | `main`                                    |

Rules:

- The prompt author controls placement of the issue link/number by writing
  `{{.URL}}` / `{{.Number}}` wherever they want.
- **Back-compat / safety net:** if a prompt references *none* of the issue
  fields, agentloop appends the current fixed trailer (issue number, title, URL,
  body) so the agent still receives the context. If the prompt references at
  least one field, no trailer is appended (the author is in control).
- Template execution errors (bad field, malformed action) move the issue to
  `NeedSupervisor` with an explanatory comment — same failure path as any other
  start error. A bad template is a config bug a human should see.

### 3. agentloop does not parse or verify the PR

The agent's final message (which should include the PR URL) is posted as the
issue comment, and the issue moves to the prompt's OutputLabel
(`loop/code-done`). agentloop does not try to confirm a PR was actually opened —
that is left to normal review/CI, consistent with the README's stance on merge
conflicts ("it gives you the knobs and you decide").

## Out of scope (explicitly not now)

- agentloop creating/merging PRs itself.
- Auto-rebasing the clone when the head branch moves (README already calls this
  out as the user's responsibility).
- Per-prompt PR templates beyond what `text/template` in the prompt body gives.

## Implementation steps (when we build it)

1. Add `RepoURL` and `HeadBranch` to `agent.Issue`; populate them in
   `startOne` from `r.Loop.Config`.
2. Rewrite `agent.RenderPrompt` to run the body through `text/template`, with
   the "no fields referenced → append the legacy trailer" fallback.
3. Add tests: templated placement, the no-field fallback, and a template error
   surfacing as a start failure.
4. Update `example/loop/agentloop/prompts/code.md` to use `forge pr create` with
   `{{.Number}}` / `{{.HeadBranch}}`, and note the forge-on-PATH requirement in
   the README.
