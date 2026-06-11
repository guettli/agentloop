No version bump needed — repo is already on the latest acpx (0.10.0, released 2026-05-23, pinned via `package.json:7` and `pnpm-lock.yaml`). Below is the plan documenting the finding and what to do if/when a newer release lands.

## Finding

- Currently pinned: **acpx 0.10.0** (`package.json:7`, lockfile, last bumped in commit `d1f91ec`).
- Latest published on npm + GitHub as of 2026-06-11: **0.10.0** (released 2026-05-23, ~3 weeks ago).
- No `0.11.x` tag exists. Nothing to upgrade today.

## What changed in 0.10.0 vs the previously pinned 0.9.0

- New: `acpx sessions export` and `acpx sessions import` — portable session archives between machines.
- No breaking changes documented.
- No bug fixes documented.

For agentloop today, `sessions export/import` is *not* useful: agentloop already owns its sessions under `~/.acpx/sessions/<agentloop-<repo>-issue-<NNNN>>` and never moves them across hosts. The worker Pod is short-lived and the session resume path (`session/resume` / `session/load`) is already wired (see `README.md:202-208`, `README.md:317-323`). No code change in agentloop is unlocked by 0.10.0.

## Context: what landed in 0.9.0 (already adopted via the `0.10.0` pin)

Listed for completeness so future readers don't re-investigate:

- Default Codex adapter switched to `@agentclientprotocol/codex-acp` with ACP-advertised model selection.
- Slophammer TypeScript quality gates (acpx-internal, not user-facing).
- CLI fixes for `--version` after `--`, raw-command routing, and module-import side effects.
- Agent-side `session/list` improvements.

None of these required agentloop code changes — they are internal to acpx — and the `0.10.0` bump already picked them up.

## Recommendation

**Close the issue as "no action needed; already on latest."**

## If a newer acpx ships later

Standard upgrade path is in `README.md:1057-1061`:

1. Edit `package.json` — change `"acpx": "0.10.0"` to the new version.
2. Run `./run pnpm install` to refresh `pnpm-lock.yaml`.
3. Commit both files.
4. Re-run `task install-acpx` (or `pnpm install --frozen-lockfile`) locally to materialize `node_modules/.bin/acpx`.
5. Re-run `task check` to confirm nothing in agentloop's JSON-RPC parsing or session/CLI flag plumbing regressed against the new acpx output.

Things to spot-check on any acpx bump (these are agentloop's coupling points to the acpx CLI surface):

- `--format json` output shape parsed in `internal/agent/result.go` and `internal/agent/transcript.go` — terminal `session/prompt` result, error messages, and the truncated-output crash signature in `README.md:382-389`.
- Session lifecycle CLI: `<agent> sessions ensure --name <session>` synchronous precall and `<agent> -s <session>` resume semantics (`README.md:317-323`).
- `globalArgs: [--approve-all]` semantics in per-repo `acpx-config` (`README.md:310-313`) — non-interactive auto-approval must still work.
- The `--approve-all` flag name and the `acpx <agent> …` invocation shape used in `internal/agent/agent.go` / `internal/agent/dispatcher.go`.

If 0.10.0 → next bump introduces breaking changes to any of the above, file a follow-up issue rather than bundling the migration into the version bump.
