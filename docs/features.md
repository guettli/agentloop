# Features

Configuration for each of these lives on the prompt front-matter or on
the repo config — both stored in the config DB and editable via the
Web UI's **Add repo** flow. The field names below are the ones the UI
form and the underlying DB rows use:

- **CI gate** (`ciGateLabel`) — hold a successful code run until CI on
  its PR is green; resume the same agent session to fix CI failures
  (`maxCIFixes`).
- **Auto-merge and `waiting-for-review`** — heal a code PR (fix CI,
  merge base on conflict) and either auto-merge on the `automerge`
  marker or flag it `waiting-for-review`.
- **Stacked PRs** (`Depends on #N`) — stack a child PR on an open
  parent PR's branch and retarget it once the parent merges.
- **Routing** (`routes:`) — let the agent pick the next label itself
  by emitting `<!-- loop-route: <token> -->`. No marker means the
  prompt's default `outputLabel`; so do `none`, `null`, `nothing` and `-`
  unless the prompt declares a route of that name. Any other undeclared
  token escalates to `NeedSupervisor` with a comment listing the declared
  routes and naming the run's open PR, if there is one.
- **Repo readiness check** (`reportIssue`) — run an agent in the real
  worker environment to verify it has the tools, docs and tokens to plan
  and develop, and file the findings as a fresh, chained issue. See
  [Repo readiness check](#repo-readiness-check) below.
- **Retro** (`reportIssue`) — look back at recent acpx runs for harness
  gaps (missing tools, permission denials, timeouts, unreachable
  resources) and file them for the planner. See [Retro](#retro) below.
- **Crash recovery** — a mid-run agent crash is transparently resumed
  against the same session (`maxRestarts`, `maxInfraRetries`,
  `maxTimeouts` — each budget independent).
- **Mid-run diff check** — if the user edits the issue while the agent
  runs, the same session is resumed with the diff (`maxIssueUpdates`).
- **Rate limit** — per-issue ceiling (default 10 starts/hour) via
  `rateLimitWindow` / `rateLimitMax`.
- **Cost cap** (`maxIssueCostUSD`) — a per-issue budget in dollars.
  Once an issue's cumulative estimated spend across all of its runs
  (plan + code, every retry and resume) reaches the cap, the loop stops
  starting or resuming agents on it and escalates to `NeedSupervisor`
  instead of burning more budget; clearing the label resets the budget.
  Off by default (`0` disables it), so an upgrade preserves today's
  behaviour. The per-run cost is acpx's reported figure when present,
  otherwise a flat-rate token estimate (the same number
  `agentloop retro` reports).
- **Dependencies** — `Depends on #N` in an issue body blocks it until
  the referenced issue closes; a managed reverse-deps block on the
  parent lists everything waiting on it.
- **CI workflow failure tracking** — each tick opens a `loop/code`
  issue for every failing GitHub Actions workflow.
- **Supervisor notifications** and **idle / stuck alerts** — one-line
  messages via [shoutrrr](https://containrrr.dev/shoutrrr/) URLs on
  every `NeedSupervisor` escalation, on an idle repo, or on an
  unexplained zero-starts tick — or the same conditions as
  Prometheus/Alertmanager alerts. See
  [Supervisor notifications](#supervisor-notifications) below.
- **AI tools** (`tools:`) — route individual issues to different
  agents/accounts by label, on top of one repo's base acpx-config. See
  [AI tools](#ai-tools) below.
- **OpenRouter** — no code change; point an AI tool (or the base
  acpx-config) at OpenRouter by exporting `ANTHROPIC_BASE_URL` /
  `OPENAI_BASE_URL` on the worker via an injected secret. See
  [AI tools](#ai-tools).
- **Injected secrets** — hand the agent secrets as env vars at three
  levels (instance / repo / issue) via optional, convention-named
  Kubernetes Secrets; no value is stored in the config DB. See
  [Injecting secrets into workers](../KUBERNETES.md#injecting-secrets-into-workers).
- **Long-lived Claude setup-token** (experimental, off by default) — run
  the fleet on a ~1-year `claude setup-token` credential instead of the
  subscription OAuth session, trading a reconnect whenever the session
  lapses for one rotation a year. Still billed to the subscription. Needs
  `AGENTLOOP_CLAUDE_SETUP_TOKEN=experimental` on the daemon; the session
  login remains the recommended path. See
  [KUBERNETES.md §Long-lived setup-token mode](../KUBERNETES.md#long-lived-setup-token-mode-experimental-not-the-recommended-path)
  and [Web UI §Long-lived token](web-ui.md#long-lived-token-experimental).

## AI tools

A repo runs one **base acpx-config** (which agent to invoke and with
what flags — the `agent` / `agents` / `globalArgs` / `promptArgs` /
`account` / `timeout` fields). AI tools let you keep that base and route
*individual issues* to a different agent or account by label — for
example a Claude subscription for most work and an OpenRouter-backed
agent for the rest — without a second repo.

A tool can also be bound to a **prompt** instead of an issue, which is how
one repo runs one phase on one agent and another phase on a different one —
see "Per-prompt tools" below.

Declare them under `tools:` in the same acpx-config — the **acpx-config** card
on the repo's detail page, or `GET`/`PATCH /api/v1/repos/{name}/acpx-config`.
Both are gated on the *write* scope rather than the read scope: an acpx-config
can carry an `env:` map, so anyone who reads it should already be able to
rewrite it. Keep secrets out of `env:` regardless — the worker reads them from
its Kubernetes Secret (see the example below). Each tool has an
operator-chosen `name` and `label`, both required and unique, plus any
of the base fields to override:

```yaml
agent: claude
globalArgs:
  - --approve-all

tools:
  # Same Claude CLI, pointed at OpenRouter. The non-secret base URL is
  # configured directly in tool `env:`, while the secret API key is supplied
  # via the Kubernetes Secret.
  - name: openrouter
    label: ai/openrouter
    account: openrouter
    env:
      ANTHROPIC_BASE_URL: https://openrouter.ai/api
    promptArgs:
      - --model
      - anthropic/claude-sonnet-5

  # A different agent CLI entirely for issues labelled ai/codex.
  - name: codex
    label: ai/codex
    agent: codex

  # Google's Gemini CLI (via `gemini --acp`) for issues labelled ai/gemini.
  # GEMINI_CLI_TRUST_WORKSPACE lets the CLI run non-interactively in the
  # worker's checkout. The API key is delivered as GEMINI_API_KEY (see below).
  - name: gemini
    label: ai/gemini
    agent: gemini
    env:
      GEMINI_CLI_TRUST_WORKSPACE: "true"
    promptArgs:
      - --model
      - gemini-3.1-pro-preview-customtools
```

The model above is the Pro tier — the Gemini analogue of the fleet-default
`opus[1m]` pin. Two caveats bite in ACP mode:

- The name must be one the **ACP agent advertises**, which is NOT the same set
  as the [public model list](https://ai.google.dev/gemini-api/docs/models):
  `gemini --acp` exposes ids like `gemini-3.1-pro-preview-customtools` (the
  `-customtools` variant is the pro model wired for ACP's custom-tool calls).
  Pin an unadvertised id and the run fails fast with
  `Cannot apply --model "…": the ACP agent did not advertise that model`
  followed by the exact available set — copy the id from there.
- `-preview` ids are rotated/retired over time (e.g. `gemini-3-pro-preview`
  was shut down 2026-03-09), so re-check that list when a run starts rejecting
  the model; a flash id (e.g. `gemini-3.5-flash`) is the cheaper/faster tier.

Gemini authenticates with a Google AI Studio API key delivered to the worker
as the `GEMINI_API_KEY` env var (from the `agentloop-worker-env` Secret; see
[KUBERNETES.md](../KUBERNETES.md)). Because `gemini --acp` does not
auto-select an env key, the worker also writes `~/.gemini/settings.json` with
`security.auth.selectedType: gemini-api-key` before launch — without it the
agent returns "Authentication required" despite the key being present. The worker
writes this because `ensureGeminiAPIKeyAuth` runs inside `agent.Run`.
There is no subscription/OAuth option: Google ended consumer Gemini CLI
"Login with Google" on 2026-06-18, so a Gemini/AI Pro subscription cannot
drive a headless agent — use an API key (or Vertex AI), which is also what
OpenClaw recommends for the same acpx launcher.

#### Reading a gemini failure

Gemini's ACP layer flattens **every** unexpected handler exception to exactly
`message: "Internal error"` and puts the real text in the JSON-RPC error's
`data.details`. acpx keeps `data` but its default *text* output prints only
`message` — so a bare `Internal error` means "gemini threw, and nobody printed
what". Every `acpx sessions ensure` agentloop runs therefore passes
`--verbose --format json` (unless your `globalArgs` already set either), which
emits the whole error object and passes gemini's own stderr through. The
extracted cause is quoted into the issue comment; the untruncated output is on
the run's stderr page under `--- agentloop preflight agent output ---`.

One thing to know when pinning a model: the pin does not apply to `sessions
ensure`. agentloop passes the config's `globalArgs` to `ensure` but not its
`promptArgs` — and on acpx 0.19.2 `ensure` ignores `--model` even when it is in
`globalArgs` (verified: an ensure with a deliberately bogus id still created the
session). So `ensure` creates the session on the **agent's own default model**
and the pin takes effect at prompt dispatch. If that default is retired or
unavailable in the worker, `ensure` is where it surfaces — and it will surface
as the flattened `Internal error` above, not as a model-name error.

Routing rules:

- An issue that carries a tool's `label` is dispatched with that tool's
  fields applied on top of the base config; a set field replaces the
  base value (lists replace wholesale — they are not appended; `env` maps
  are merged with tool keys overriding base keys), and an unset field inherits
  the base. Overriding `agent`/`agents` also resets the fallback agent list,
  so the base agent never leaks into the run.
- The **name and label are yours** — agentloop hard-codes no provider
  or tool names. Name them for whatever they mean to you.
- With **no** tool label the issue runs the base config unchanged, so
  existing repos are unaffected until you add a `tools:` block.
- If an issue somehow carries several tool labels, the **first tool in
  declaration order** wins, deterministically.
- Tool selection is orthogonal to the `loop/*` state machine: add the
  tool label alongside `loop/plan` / `loop/code`. The resolved config is
  what the worker Pod runs; the worker never sees the tool list.
- A prompt's `tool:` **wins over the issue's tool label** for that prompt's
  runs (see below).
- **Validation via doctor**: Passing `--acpx-config <file>` to `agentloop doctor`
  extracts and validates all agent binaries declared across both the base configuration
  and every `tools:` override, catching missing executables before an issue with that
  label is dispatched.

### Per-prompt tools

A tool label routes a *whole issue* to one agent. That cannot express "code on
Claude, review on Gemini": one issue carries the same labels through plan,
code and review, so every phase would go to the same agent.

A prompt's `tool:` field names a tool by `name` and applies to every run of
that prompt, whatever the issue is labelled:

```yaml
# the review prompt's front-matter
tool: gemini
```

This is what the built-in [review step](label-state-machine.md#built-in-review-prompt)
uses to have a *different* model check the code before it merges. A second,
independent model catching bugs before merge is exactly where a different
provider earns its keep.

Naming a tool the acpx-config does not declare is rejected at config load —
never a silent fallback to the base agent, because a review that quietly ran
on the model that wrote the code is worth less than no review. The same rule is
enforced at runtime: a `reviewsPR` prompt whose `tool:` stops resolving (the
acpx-config changed under a running loop) does not fall back to the base agent
either — it parks the review lane, see
[a reviewer that cannot start](label-state-machine.md#when-the-reviewer-cannot-start).

And the case validation cannot reject: a `reviewsPR` prompt that declares **no**
`tool:` at all runs on the base config — i.e. on the model that wrote the code.
The built-in review prompt is in exactly that shape, because tool names are
yours and it cannot hard-code one. Config load therefore logs a warning naming
the review prompt, the prompt feeding it and the shared agent. Give the review
prompt a `tool:`; the warning is the only signal, since rejecting the config
would take down every fleet that adopted the built-in prompt as-is.

Watch the model when the tool switches agent. Anthropic model ids are not
portable — handing `opus[1m]` to `gemini --acp` makes the run fail before the
agent does any work (`Cannot apply --model "opus[1m]": …`). Both routes that
used to leak the base's model into another agent's run are now closed
automatically: a top-level `model:` field, and a `--model` left in inherited
`globalArgs`/`promptArgs`, are dropped (with a warning) for a tool that selects
a different `agent:` and names no model of its own. Still give the tool its own
`model:` (or `promptArgs`) rather than relying on that — the drop leaves the
agent on *its* default model, which is a choice you should be making.

The run footer agentloop appends to every posted result names the agent and
account that produced it, so which model wrote a given review is visible on
the PR.

### OpenRouter

OpenRouter is just an AI tool (or base config) whose worker env points
the agent CLI at OpenRouter:

1. Put the secret key on the worker as env, via a convention-named
   Kubernetes Secret (see [Injecting secrets into
   workers](../KUBERNETES.md#injecting-secrets-into-workers)). No secret
   value is ever stored in the config DB. **Mind the base-URL suffix — it
   differs per API dialect, because each client appends its own path:**

   | Agent CLI | Env | Value |
   |-----------|-----|-------|
   | Claude-family (Anthropic Messages API — appends `/v1/messages`) | `ANTHROPIC_BASE_URL` | `https://openrouter.ai/api` |
   | OpenAI-compatible (appends `/chat/completions`) | `OPENAI_BASE_URL` | `https://openrouter.ai/api/v1` |

   The Claude path is `…/api`, **not** `…/api/v1` — OpenRouter serves the
   Anthropic Messages API (streaming included) at `/api/v1/messages`, and
   the client adds the `/v1/messages`, so `…/api/v1` would double it to
   `/api/v1/v1/messages` (404). Verified against OpenRouter 2026-08-21.
2. Add a `tools:` entry with a label of your choice (e.g. `ai/openrouter`)
   setting `env: {ANTHROPIC_BASE_URL: https://openrouter.ai/api}` and
   selecting the agent/account/model you want (`--model anthropic/claude-…`
   or any id from OpenRouter's model list), and label an issue with it.
   Because non-secret base URLs can be set directly in tool `env:`, Claude-native
   and OpenRouter runs seamlessly coexist on the same instance without requiring
   per-issue Secrets.

## Supervisor notifications

The **Supervisor notify URLs** field on a repo's *Alerts* section (Web
UI) is a comma-separated list of
[shoutrrr](https://containrrr.dev/shoutrrr/) URLs. Each URL targets one
delivery channel (Slack, Telegram, SMTP, generic webhook, …); a single
event fans out to every configured channel.

Notifications fire when:

- an issue is observed carrying the `NeedSupervisor` label for the
  first time (an agent asked a human to take over),
- no agent has been started on the repo for at least the *idle alert
  window* (default 6h; 0 disables), or
- input issues are visible but no agent starts and no counter
  explains the zero for at least the *stuck alert window* (default
  30m; 0 disables — this is the credential-outage detector).

Example URLs (see the
[shoutrrr documentation](https://containrrr.dev/shoutrrr/) for the full
syntax of each service):

- Slack — `slack://token-a/token-b/token-c`
- Telegram — `telegram://token@telegram?chats=@channel`
- SMTP — `smtp://user:pass@host:port/?from=a@example.com&to=b@example.com`
- Generic webhook — `generic://example.com/hook`

URLs are validated when the repo is saved: a malformed URL is rejected
so the misconfiguration surfaces at edit time rather than on the first
event.

shoutrrr is the zero-infrastructure path and the only one that carries a
specific issue's title and URL in the message body. If you already run
Prometheus + Alertmanager, the same three conditions are also expressible
as metric alerts — plus a *loop-not-ticking* liveness alert that a
notifier running inside the daemon cannot raise. See
[docs/alerting/](alerting/) for ready-to-load rules (idle, stuck,
`NeedSupervisor` and liveness) and an Alertmanager route example. The two
paths are complementary; use either or both.

## Repo readiness check

The most expensive failure mode agentloop has is a worker that *looks*
ready but silently lacks a tool, a doc or a token: the agent shells out,
the command is missing, and the run "succeeds" while producing broken
commits (see [Dev environment](dev-environment.md)). The **repo-check**
built-in prompt is a preflight for exactly that.

It is a normal loop prompt, so you start it the same way as any other:
add its input label `loop/repo-check` to an issue (the *trigger* issue),
from the Web UI or the forge. Because it runs as an ordinary loop run it
lands in the **real worker environment** a planning or coding agent would
get — same image, same clone, same mounted secrets — and checks, by
actually running things:

1. the build/test/lint toolchain is present and works,
2. the repo carries enough docs (`CLAUDE.md`/`AGENTS.md`, README, …) to
   orient an agent,
3. every API token and secret the workflow needs is set (presence only —
   values are never printed, and the write boundary redacts them anyway),
4. the forge API is reachable and the worker has the write access needed
   to push a branch and open a PR.

Unlike other prompts, a repo-check run does **not** comment on the
trigger issue. Its final message — a readiness report with a verdict, a
per-item ✅/⚠️/❌ checklist and a *Gaps & fixes* section — is filed as a
**new issue** each run, labelled `repo-check-report` (a plain,
non-`loop/` marker so it survives the plan workflow) plus `loop/plan`, so
the planner picks up whatever gaps it found and turns them into work.
Each report links back to the previous one and the previous report gets a
forward-link comment, so the readiness history forms a chain. The trigger
issue itself moves to `loop/repo-check-done` and can be re-armed to run
the check again; it accumulates a one-line pointer to each report it
files.

The `reportIssue: true` front-matter flag is what turns a prompt's final
message into a filed-and-chained issue; it ships on the built-in
repo-check and retro prompts.

## Retro

Where repo-check probes the *current* environment, the **retro** built-in
prompt looks back at how agentloop's own agents have actually been running
and hunts for **harness gaps** — the times the worker environment, not the
agent, was at fault: a missing binary (`command not found`), a permission
denial, a run killed by its timeout, a tool the agent retried in a loop, or
a registry/API it could not reach. These are the strongest signal that the
harness needs fixing, and they are easy to miss one run at a time.

Start it like any other prompt: add `loop/retro` to an issue. The retro
agent reads the recent run history through the same read-only observability
stacks the weekly monitoring report uses (otelhouse logs/traces — where the
acpx transcript and worker stderr land — plus VictoriaMetrics and Parca),
which are wired into the worker as optional credentials; a loop that has not
been granted them reports that it cannot run a retro and stops rather than
guessing.

Like repo-check, a retro run does **not** comment on the trigger issue: its
findings — a verdict, a per-gap **Findings** list with the quoted evidence,
and an actionable **Fixes** list — are filed as a **new issue** each run,
labelled `retro-report` (a plain, non-`loop/` marker) plus `loop/plan`, so
the planner turns each gap straight into work. Successive retros chain to one
another, and the trigger moves to `loop/retro-done` and can be re-armed.

(This is distinct from the `agentloop retro` CLI command, which prints a
read-only run-cost summary across loops. The retro *prompt* is the
LLM-driven harness-gap analysis described here.)

## Repo routing

When several repos are managed by one AgentLoop instance, an issue is
sometimes filed in the wrong one. With **repo routing** enabled
(`repoRoutingEnabled` on the repo config, off by default), the loop looks
at each freshly filed issue from an allowlisted author and, when it clearly
belongs in a *different repo configured in this same instance*, asks the
author to confirm and then moves it.

The mechanism:

1. A detection agent is given the issue and the list of the **other
   configured repos** — and only those. A repo the forge token can see but
   the operator has not configured is never a candidate, so routing can
   never move an issue somewhere the instance does not manage. Only repos on
   the **same forge host** are offered, because that is what GitHub's issue
   transfer supports.
2. If the agent finds a better home, the loop comments on the issue asking
   the author to reply `yes` to move it or `no` to keep it, and parks the
   issue under the plain `repo-move-proposed` label.
3. On a `yes` the issue is transferred (GitHub's `transferIssue`, which
   keeps the issue's history and comments) to the matching repo, where that
   repo's own loop picks it up. On a `no` the issue stays put. On a forge
   without issue transfer, the loop instead asks for the move to be done by
   hand.

Detection runs at most once per issue and once per tick, so the cost stays
predictable on a busy repo.

## Inspecting state

- `agentloop status` — read-only snapshot of every repo, derived from
  `repo-data/`. Works offline, alongside the leader.
- `agentloop cluster-status` — the laptop-side counterpart. Resolves the
  leader and fetches the same numbers over the network.
- `/metrics` — Prometheus text exposition on `daemon`/`serve`. Tick
  summary keys land as `agentloop_tick_*_total{loop}`, but only once
  observed: a counter that has never been incremented has no series yet,
  so a fresh daemon exposes far fewer than the full key set.
  `agentloop_tick_duration_seconds` is a histogram (`_bucket` / `_sum` /
  `_count`), and a `target_info` series carries the resource attributes.
  The same meters are *also* pushed over OTLP when an exporter endpoint is
  configured — nothing scrapes the daemon on the cluster's behalf. See
  [Observability](otel.md).
