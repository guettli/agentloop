## Goal

Add a separate config knob for trusted automation authors (forge CI bots like `forgejo-actions`, `github-actions[bot]`) so issues they file with an input label are picked up by the loop, while keeping the human `usernames` allowlist exactly as is.

## Design

A single new optional config field, kept distinct from `usernames` so the security boundary is explicit:

```yaml
usernames:
  - guettli
botUsernames:        # optional, defaults to empty
  - forgejo-actions
  - github-actions[bot]
```

Rationale for a separate list (rather than merging into `usernames`):
- The README documents `usernames` as the human trust boundary; reusing it for bots would silently re-purpose existing operator configs.
- Validation differs: `usernames` is required and non-empty; `botUsernames` is optional.
- It makes the security tradeoff readable at a glance in a deployed `config.yaml`.

The combined set is consulted everywhere the current allowlist is consulted, so bots are treated as first-class trusted authors once the operator opts in. We do **not** introduce label-gated implicit trust in this PR — keep the matrix small: either a name is configured or it is not.

## Changes

### 1. `internal/config/config.go`

- Add `BotUsernames []string` to `Config` and `botUsernames []string` to `configYAML`.
- Wire it through `Load`.
- `validate()`:
  - `BotUsernames` is optional; if present, each entry must be non-empty.
  - Reject overlap with `Usernames` (configuration smell — pick one bucket).

Doc-comment on the new field summarising the trust tradeoff: bots in this list can task the loop and their PR comments will retrigger agents the same way a human's would.

### 2. `internal/loop/loop.go`

- Replace the two existing helpers with one source of truth:
  ```go
  func (r *Runner) loginAllowed(login string) bool {
      for _, u := range r.Loop.Config.Usernames    { if login == u { return true } }
      for _, u := range r.Loop.Config.BotUsernames { if login == u { return true } }
      return false
  }
  ```
  `authorAllowed` keeps its signature and continues to call `loginAllowed`. The eligibility skip message at `loop.go:2290` keeps mentioning the `usernames` allowlist — update the wording to "neither the usernames nor botUsernames allowlist" so the existing skipped-log makes the new option discoverable.

### 3. `internal/loop/snapshot.go`

- `captureSnapshot` and its two callers at `loop.go:1212` and `loop.go:2375` currently pass `r.Loop.Config.Usernames`. Change them to pass the union (e.g. `r.Loop.Config.AllowedAuthors()` — a small method on `Config` that returns `append(Usernames, BotUsernames...)`).
- No change to `filterCommentsByAuthor` logic — it already drops `agentloopCommentPrefix` lines, which is what protects against agentloop's own bot identity if the operator also lists it.

### 4. `example/loop/agentloop/config.yaml`

Add a commented-out `botUsernames` example with a one-line note on the security tradeoff (a forge-controlled identity can now task the loop).

### 5. `README.md`

Short paragraph under the section that explains `usernames`:
- What `botUsernames` is for and the canonical names for the common forges (`forgejo-actions`, `github-actions[bot]`, `gitea-actions`).
- The tradeoff: an attacker who can push to a repo workflow can file issues to the loop. Mitigations: keep the input-label sets minimal; restrict who can push to default-branch workflows.

### 6. Tests

`internal/config/config_test.go`:
- `TestBotUsernamesParsed` — list loaded from YAML.
- `TestBotUsernamesEmptyByDefault` — absent field stays empty/nil.
- `TestBotUsernamesOverlapRejected` — same name in both lists is a load error.
- `TestBotUsernamesEmptyEntryRejected`.

`internal/loop/` — extend the existing eligibility/skipped tests (search for the existing skip-by-author test around `authorAllowed`):
- Issue authored by a name in `BotUsernames` with the input label → `start()` runs (use the same harness the existing happy-path test uses).
- Issue authored by a name in neither list → still skipped, `skipped` counter increments, reason mentions the allowlist.
- (Light) snapshot test: with `BotUsernames=[bot]`, a comment authored by `bot` is preserved by `filterCommentsByAuthor`; without it, the comment is dropped.

## Out of scope (intentionally)

- Label-gated implicit trust ("auto-trust the forge's own CI identity for issues carrying an input label"). The issue lists this as optional; deferring it keeps the trust model boolean and easier to reason about. If wanted later, it can be added as a `botInputLabels` map without breaking this change.
- Per-prompt bot allowlists. Today's `usernames` is loop-wide; matching that keeps the mental model unchanged.
- Changing the existing `skipped` log format beyond the one wording tweak.

## Acceptance check against the issue

- Issue from `forgejo-actions` with `loop/code` and `forgejo-actions` in `botUsernames` → eligible, started. ✔
- Issue from `forgejo-actions` without `botUsernames` configured → still skipped with the existing reason. ✔
- Sharedinbox #549 unblocks once the operator adds `forgejo-actions` to `botUsernames`. ✔
- Tests cover both started and skipped paths for a bot author. ✔
