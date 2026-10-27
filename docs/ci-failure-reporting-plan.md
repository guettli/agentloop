# Plan: generic CI/deploy-failure → loop issue

Status: proposal (design only — no code in this doc)

## Problem

When a repo's CI or deploy pipeline fails in a way a coding agent could fix, we
want an **actionable loop issue** to be opened automatically (labelled so the
`code` prompt picks it up), instead of the failure only flipping a status label
or being silently ignored.

Today, repos that want this **hand-roll it** in their own workflows. Example —
`guettli/sharedinbox` `.github/workflows/firebase-tests.yml` has a
`if: failure()` step running ~50 lines of inline Python that calls the GitHub
API to:

- create an issue titled `"Firebase Tests failed — find root cause and fix"`,
- with labels `["loop/code", "automerge"]`,
- deduped by checking for an existing open issue with that exact title.

A second case just appeared: `sharedinbox` now gates its release on a KVM launch
smoke test inside `deploy.yml` (before the Play Store upload). When that gate
catches a crash the **Deploy** workflow fails — and right now nothing opens an
issue for it; it only flips a `CI/Full-Fail` health label. We do **not** want to
copy-paste the firebase Python into `deploy.yml`.

## Key finding: agentloop already does this — generically

`internal/loop/loop.go:736` `checkCIWorkflows` already implements exactly this
pattern, daemon-side, for every watched loop:

- Runs every tick (`loop.go:357`), after prompts/supervisor so new issues don't
  race within a tick.
- Polls `Tracker.ListWorkflowRuns` (`tracker.go:201`) and, for any run whose
  `Conclusion == "failure"`, opens an issue:
  - title `"CI workflow failed: <WorkflowName>"` (`ciFailureIssueTitle`, loop.go:782),
  - body with the run URL (`ciFailureIssueBody`, loop.go:789),
  - labels `[codeLabel, config.CIFailureLabel]` — the `code` prompt's InputLabel
    (`ciInputLabel`, loop.go:504) plus the `ci-failure` marker.
- Dedups by consulting all open issues carrying the `ci-failure` marker
  (`loop.go:748-755`) and skipping titles already present.
- Closes the tracking issue again once the workflow is green — but only on a
  run the repository itself triggered (`push`, `schedule`, `workflow_dispatch`
  or `merge_group`, the last one including GitHub's temporary
  `gh-readonly-queue/<base>/…` branch) **on the default branch**, and only
  while no loop-opened fix PR for the issue is open
  (`closeRecoveredCIIssue`). A fix branch's own `pull_request` run never
  counts: `ListWorkflowRuns` reduces the Actions listing to "most recent run
  per workflow" across all branches, so the green run the loop sees is
  routinely the fix PR's own — and closing on it made orphan cleanup throw the
  fix away (#1490). A fix PR is likewise never reaped when its issue was
  auto-closed this way; it is left open with a one-off comment instead.
- Is a safe no-op when the loop has no `code` prompt or the forge reports no
  workflow runs (non-GitHub) — `loop.go:738`, `loop.go:745`.

**Implication:** for `sharedinbox`'s new deploy gate, *no per-repo code is
needed at all* — once the loop watches the repo with a `code` prompt, a failed
**Deploy** run already produces `"CI workflow failed: Deploy"` labelled
`loop/code` + `ci-failure`. The agent fixes it; the issue closes.

## Why repos still hand-roll (the real gaps)

The firebase Python exists because `checkCIWorkflows` is **not configurable**.
Three gaps force the copy-paste:

1. **Extra labels.** firebase wants `automerge` so the agent's fix lands without
   a human round-trip. `checkCIWorkflows` always uses exactly
   `[codeLabel, ci-failure]` — no way to add `automerge`.
2. **Custom title/body.** The generic body is "investigate and fix". firebase
   wants domain-specific *steps to resolve* (where to look, crash markers to
   grep). Title is also bespoke (not `"CI workflow failed: …"`).
3. **Per-workflow selection.** `checkCIWorkflows` watches *every* workflow
   uniformly. Some repos want it only for specific workflows (Deploy, Firebase
   Tests) and with different settings per workflow.

## Goal

Make the **existing** `checkCIWorkflows` rich enough to subsume the hand-rolled
cases, so repos delete their `if: failure()` issue-creation scripts and rely on
the daemon. Default behaviour stays identical (zero-config keeps working).

## Design: per-loop `ciWorkflowWatch` config

Add an optional, per-loop config block consumed by `checkCIWorkflows`. The
per-loop `Config` struct lives at `internal/config/config.go:39` (sibling fields
like `RepoURL`, `ExclusionLabels`, `SupervisorNotifyURLs`).

```yaml
# per-repo config row (Web UI "Add repo" form; historical shape shown as YAML)
ciWorkflowWatch:
  # Optional defaults applied to every failing workflow (current behaviour if omitted).
  defaults:
    enabled: true                 # set false to watch nothing (opt-out per loop)
    extraLabels: []               # added on top of [codeLabel, ci-failure]
  # Optional per-workflow overrides, matched on the GitHub Actions workflow name.
  workflows:
    - name: "Deploy"              # exact match (later: glob)
      extraLabels: ["automerge"]
      titleTemplate: "Deploy failed — release blocked by smoke test"
      bodyTemplate: |
        The release pipeline failed (most likely the KVM launch smoke test
        caught a crash before the Play Store upload).
        Run: {{.RunURL}}
        1. Open the run; find FATAL EXCEPTION / "Process … has died".
        2. Fix the release-only cause (R8 keep rule, missing dep, etc.).
        3. Close once green.
    - name: "Firebase Tests"
      extraLabels: ["automerge"]
      titleTemplate: "Firebase Tests failed — find root cause and fix"
      bodyTemplate: |
        ...
    - name: "Nightly Fuzz"
      enabled: false              # never open an issue for this one
```

Semantics:

- **Backward compatible.** No `ciWorkflowWatch` → exactly today's behaviour
  (`[codeLabel, ci-failure]`, generic title/body, all workflows).
- **Resolution order** per failing run: per-workflow entry (if `name` matches) →
  `defaults` → built-in. `enabled: false` at either level suppresses the issue.
- **Labels** are always `[codeLabel, ci-failure] ∪ extraLabels`. `ci-failure`
  stays mandatory so the existing dedup keeps working.
- **Templates** are Go `text/template` with a small data struct
  `{WorkflowName, RunURL, Conclusion, Branch}`. If `titleTemplate` is set, the
  **rendered title** becomes the dedup key (consistent with today's title-based
  dedup) — so a custom title still dedups correctly.
- **Marker stays outside `loop/`** (`ci-failure`) so it survives the
  InputLabel → InProcessLabel → OutputLabel state machine, exactly as documented
  in README "CI workflow failure tracking".

## Backward compatibility & risks

- Zero-config repos: unchanged.
- A repo that **both** keeps its hand-rolled script **and** turns on
  `ciWorkflowWatch` for the same workflow would get duplicate issues with
  different titles (the script's title vs the template's). Migration (below)
  removes the script; until then, keep `ciWorkflowWatch.workflows[].enabled:
  false` for workflows still handled by a script. Document this overlap.
- `ListWorkflowRuns` is GitHub-only (`tracker.go:201`). On Gitea/GitLab the
  block is a no-op — same as today. Repos needing failure→issue on non-GitHub
  forges fall back to the push API (alternative below).

## Migration

1. Land the config feature (default off-changes-nothing).
2. In `sharedinbox`: add `ciWorkflowWatch.workflows` entries for `Deploy` and
   `Firebase Tests` (with `automerge` + bodies), then **delete** the inline
   Python `if: failure()` step from `firebase-tests.yml`. The new `deploy.yml`
   smoke gate needs **no** new code — the Deploy workflow failing is enough.
3. Repeat for any other repo with hand-rolled failure→issue scripts.

## Alternative considered: push API / GitHub Action

The Explore of this codebase floated a `POST /api/v1/loops/{name}/issues`
endpoint plus a `contrib/` GitHub Action that repos call from a failure step.

Rejected as the *primary* mechanism because it does **not** remove the
duplication the user is complaining about — every repo would still author a
workflow step that calls the endpoint. The pull/config approach above means
repos author **nothing** (the daemon already watches their Actions).

Keep the push API as a **secondary, additive** option for two cases the pull
model can't serve:

- **Non-GitHub forges** (no `ListWorkflowRuns`).
- **Sub-workflow granularity** — reporting a specific failed *step/job* with
  custom context, rather than "the whole workflow failed".

If/when built, it should reuse `Tracker.CreateIssue` (`tracker.go:206`) and the
existing `/api/v1` Bearer-token `act` scope (`docs/api.md`), and apply the same
`ci-failure` marker + dedup so push and pull issues coexist without dupes.

## Implementation steps (when approved)

1. `internal/config/config.go` — add `CIWorkflowWatch` struct + field on the
   per-loop `Config` (≈ line 39+); parse/validate (unknown keys, bad templates).
2. `internal/loop/loop.go` `checkCIWorkflows` (736-777) — thread the config:
   per-run resolve enabled/labels/title/body; render templates; keep dedup on
   the resolved title; keep `ci-failure` mandatory.
3. Factor `ciFailureIssueTitle`/`ciFailureIssueBody` (782-794) into
   template-aware helpers with the built-in strings as defaults.
4. `EnsureLabel` for any `extraLabels` that are loop-managed (or document that
   `automerge` etc. must already exist — the firebase script assumes they do).

## Testing

Follow the existing narrative-subtest style in
`internal/loop/ci_workflow_test.go` (fake tracker, call `Run()`, assert tracker
side effects):

- default config → unchanged labels/title/body (regression);
- per-workflow `extraLabels: [automerge]` → issue carries it;
- `titleTemplate` → custom title **and** dedup keyed on rendered title;
- `enabled: false` → no issue for that workflow;
- template render error → surfaced, not a silent skip.

## Docs

Update the README "CI workflow failure tracking" section (≈ line 677) to
document `ciWorkflowWatch`, and add a "migrating off hand-rolled failure
scripts" note pointing at the `sharedinbox` example.

## Open questions

- Glob/regex workflow matching, or exact-name only to start? (Start exact.)
- Should `extraLabels` be auto-created via `EnsureLabel`, or required to
  pre-exist? (Lean: require pre-exist for non-`loop/` labels like `automerge`,
  matching today's implicit assumption.)
- Per-workflow `branch` filter (only open issues for default-branch failures)?
  `ListWorkflowRuns` already returns the latest run; confirm it's
  default-branch-scoped before relying on it.
