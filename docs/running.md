# Running

## Add a repo

The daemon reads its repo configuration from a single SQLite database
(`--config-db`, default `$XDG_CONFIG_HOME/agentloop/config.db`), and
that database is the sole source of truth. Provision every repo
through the embedded Web UI's **Add repo** flow (issue #700). The
built-in `plan`/`code` prompts run out of the box — the UI seeds them
alongside the new repo's rows, and lets you override or add prompts
from the same screen.

The earlier `agentloop init` / `agentloop config import` / `agentloop
config export` commands and the `repo/*/config.yaml` file layout were
removed in issue #839. If you run those commands they exit with a
migration message pointing at the Web UI; if the daemon finds a
leftover `repo/` tree next to `--config-db` it refuses to start so
the stale files cannot silently drift from what the DB thinks is
live.

## Authentication

AgentLoop authenticates to the forge the same way [`forge`][forge] does:
a domain-specific env var (`GITHUB_TOKEN`, `GITLAB_TOKEN`, …), a
`FORGE_TOKEN` fallback, or `~/.config/forge/config`. Coding prompts
additionally need push scope. On GitHub the loop token also needs the
`actions: write` permission on every managed repo for the CI-flake
auto-rerun (a `POST .../rerun-failed-jobs`, issue #830) to work; without
it that call returns 403 and the flake escalates to a human instead of
being re-run silently. AgentLoop logs the 403 distinctly (`cannot rerun
failed jobs: token lacks actions:write`) so the gap is self-explanatory.
The agent signs in with its own credentials, stored under `$HOME` on
shared storage so they survive restarts.

Git clone/fetch/push authenticates through the same token by default (a
per-clone `credential.helper` that calls back into `agentloop
git-credential`). Operators of private-repo fleets who prefer keeping
the agentloop binary out of the git auth path can switch git to an SSH
deploy key instead. The forge API token is still required either way.

[forge]: https://github.com/git-pkgs/forge

## Webhooks

The long-running modes tick on their configured interval **and** on
forge webhooks — a labelled issue picks an agent within seconds. The
daemon signs and verifies deliveries with the `AGENTLOOP_WEBHOOK_SECRET`
env var; an optional per-repo `webhook_secret` in the config DB
overrides it for a single repo. On providers without auto-install, run
`agentloop webhook info <repo> --base-url https://your.host` to print
the URL, secret and events to register in the forge UI.

## Reverse proxies and live updates

The Web UI pushes live state through a Server-Sent Events stream
(`GET /api/v1/events`). Reverse proxies that buffer, compress or split
`text/event-stream` responses leave the SPA silently stale — a state
change on the backend never reaches the browser until the tab is
reloaded (issue #907). Configure the fronting proxy to pass the stream
through unmodified:

- **nginx**: the daemon already emits `X-Accel-Buffering: no`, which
  disables nginx proxy buffering on a per-response basis. Confirm no
  `gzip on` on the SSE route (nginx will not compress this content type
  by default, so leaving the global `gzip` off is enough).
- **Cloudflare**: the daemon sets `Cache-Control: no-transform` so
  Cloudflare skips its response rewriting; leave "Auto Minify" and
  "Rocket Loader" off for the origin hosting the UI.
- **Traefik / Caddy / Envoy**: do **not** attach a `compress` /
  `encode gzip` / gzip filter middleware to the `/api/v1/events`
  route. Streaming compression buffers the response body until the
  client disconnects, which is precisely what breaks SSE.

The SPA also falls back to a 15-second REST refresh whenever the SSE
stream is not live, and shows an amber "Live updates reconnecting…"
banner so a misbehaving proxy is diagnosable at a glance rather than
manifesting as a mysteriously frozen page.
