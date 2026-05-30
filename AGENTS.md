# Project Guidelines for AI Agents

- Fail instead of guessing: For example use strict yaml parsing, fail on unknown fields.
- I prefer explicit code. Avoid fallbacks. Fail if something is missing
- Use Taskfile
- Avoid "else", use "return/continue early"
- Use nix Flake to install needed tools
- Use package manager of the correspoding language: go.mod, pnpm, ...
- Commit style: many small commits, one per feature.
- State must survive a fresh process on every cron tick — persist it under `loops/REPO/issues/NNNN.meta/`, never only in memory.
- Issue-tracker access goes through forge (`github.com/git-pkgs/forge`); agents are run via `acpx`.
- For manual issue-tracker interaction from the shell, always use the `forge` CLI, never `gh`.
  (`forge issue list`, `forge issue view N`, `forge label ...`, `forge comment ...`, etc.)
- For manual end-to-end testing use this repo itself (guettli/agentloop).
- See README.md for the design (label state machine, locking, loop steps).
