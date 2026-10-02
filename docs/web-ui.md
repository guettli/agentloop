# Web UI

`agentloop serve` (or `agentloop daemon`) ships a Svelte SPA embedded in
the binary at `/`: a dashboard of repo health over SSE, per-issue
transitions and feedback comments as buttons. Sign-in is a WebAuthn
passkey approved out-of-band by the operator
(`agentloop passkey approve <name>`). Each signed-in user connects
their own forge PAT so mutations are attributed to the real user rather
than the daemon's bot account (see [Forge identities](#forge-identities)
below).

The dashboard opens on a cross-loop "Last issues" strip: the most
recently active issues across every repo, sorted by time rather than
grouped by loop. The first seven rows show immediately; a "…" affordance
expands the strip to the full server-side cap so operators can scan
recent movement without paging into individual loops.

## Waiting for you

Inlined at the top of the dashboard is a **Waiting for you** view: the
issues whose next move is a human's, across every repo. It has three
ordered sections (issue #1037):

1. **Needs supervisor** — issues carrying the `NeedSupervisor` escalation
   label, which agentloop excludes until a human clears it. Shown first
   because a stuck loop needs attention before routine review work.
2. **PRs ready to merge** — issues whose coding agent finished and left an
   open code PR for a human to merge, oldest agent activity first. A PR
   whose CI is not green — a recorded `failure` or `pending` verdict — is
   hidden here until CI passes: the human cannot merge it yet, so it is
   waiting on CI, not on a human (issue #1064). An escalated
   `NeedSupervisor` issue is never affected — it stays in the section
   above regardless of CI.
3. **Waiting for human** — the remaining issues waiting on a human
   (questions answered, plan done, code done without an open PR, …),
   oldest agent activity first.

A repo dropdown narrows the whole view to a single repo. The same view,
already scoped to that repo, is repeated at the top of each repo page.

The counts are derived entirely from the local forge mirror plus on-disk
run metadata — no forge API calls — and ride on the same 5-second
dashboard poll that already streams over SSE, so they stay live without a
separate background job.

The breadcrumbs carry the count as a round badge: **yellow** when
something is waiting, a neutral **grey** ball when the count is zero. The
root "Dashboard" breadcrumb shows the total across all repos; a repo's
breadcrumb shows that repo's own count.

## Forge identities

Every mutation the Web UI performs on the forge (transitioning an
issue, posting a comment, retrying a run) is attributed to the
signed-in user via *their* Personal Access Token, not the daemon's bot
account. To hold those PATs at rest the server needs a symmetric
encryption key set as the `AGENTLOOP_TOKEN_ENC_KEY` env var — a
base64-encoded 32-byte value, e.g. from `openssl rand -base64 32`. The
key seals each user's PAT in the store and is used to unseal it when
the daemon acts on their behalf.

`AGENTLOOP_TOKEN_ENC_KEY` is required: the daemon refuses to start when
it is unset or not a base64-encoded 32-byte value.

Rotating the key invalidates every stored PAT — users need to
reconnect.

A connected forge token also unlocks **Browse my repos** in the Add-repo
modal: instead of pasting a URL, the operator picks one of their own
repositories from a list and the Repo URL field is filled in (name and
the known-usernames checklist auto-derive as usual). When no token is
connected the button is replaced by a hint pointing at the connect-token
panel — adding a repo by pasting its URL keeps working regardless.

## Reconnecting Claude

The Claude Max subscription login is an OAuth session Claude Code
maintains at `$HOME/.claude/.credentials.json`. Its short-lived access
token refreshes **silently** on every use via the file's embedded
`refreshToken`, so operators do not need to intervene when it hits
`expiresAt` — the CLI rewrites the file in place and the next agent run
picks up the rotated token. That is the common case.

A **fresh interactive sign-in** is only needed when the refresh token
itself is rotated or revoked server-side (typically every few weeks) or
when the credentials file is corrupted or wiped. Browser-based OAuth
requires a human to consent, so this step cannot be automated — the Web
UI's Reconnect page just makes the flow self-service rather than
requiring a shell into the pod. Related: [KUBERNETES.md
§Re-authenticating when it breaks](https://github.com/guettli/agentloop/blob/main/KUBERNETES.md#re-authenticating-when-it-breaks).

Two banner states surface at the top of the SPA:

- **Red — action required.** The token is missing, expired, or being
  rejected by the API (a 401 despite a healthy-looking file — see issue
  #794). Agent runs are already failing; reconnect immediately via the
  banner's *Reconnect Claude* link.
- **Yellow — heads up.** The token is still valid but within a week of
  its stored expiry. Reconnect at a convenient time to avoid a stalled
  queue (issue #966). No runs are failing yet.

### Long-lived token (experimental)

The session above is one of two credentials the fleet can run on. The
other is a long-lived (~1 year) token from `claude setup-token`, managed
by the **Long-lived token** card on the same Reconnect page. It still
bills against the Claude subscription; it just replaces "reconnect when
the session lapses" with one rotation a year.

It is **experimental and not the recommended path**. The card renders —
and its endpoints answer — only when the daemon sets
`AGENTLOOP_CLAUDE_SETUP_TOKEN=experimental`; otherwise it is absent
entirely.

Minting always needs a browser and a one-time consent — that part cannot
be automated — but the card offers two ways to get through it:

- **Mint on the daemon** (preferred). The daemon runs
  `claude setup-token` under a pty, the same way the reconnect flow drives
  `claude auth login`: it hands you the Anthropic sign-in link and takes
  the authorization code back. The minted token is never displayed, so it
  does not pass through a clipboard or a terminal scrollback — and where
  the CLI prints a "valid for …" line, that gives the stored expiry a real
  source instead of an estimate (if it does not, the expiry falls back to
  the labelled estimate and nothing else changes).
- **Paste one you minted elsewhere.** Run the command wherever you have a
  browser and paste the token. Slightly worse on both counts, but it
  cannot fail for environmental reasons, so it is the path that always
  works.

What changes in the UI while a token is active:

- The status card and banners describe the **token**, not the session
  file sitting unused behind it, and name a *rotation* rather than a
  reconnect. Claude Code ranks the token above the session, so
  completing the reconnect flow would not change how runs authenticate —
  the page says so explicitly instead of letting an operator discover it
  by staying parked.
- The expiring-soon window is **30 days**, not 7: rotating needs a
  browser and a subscription login, so the heads-up has to be long enough
  to schedule the chore.
- An expiry marked **estimated** was never confirmed by anyone: it is
  mint-time plus a year, and such a token can lapse earlier with no
  warning at all, which is why the label is shown rather than implied.
  Minting on the daemon avoids it — the CLI reports the validity of the
  credential it just created — and so does typing in the date Anthropic
  showed you when pasting.

`authHold` stays mode-independent: it reports that runs are failing right
now, which is the honest signal regardless of which credential they were
using. See [KUBERNETES.md §Long-lived setup-token
mode](https://github.com/guettli/agentloop/blob/main/KUBERNETES.md#long-lived-setup-token-mode-experimental-not-the-recommended-path)
for storage, worker delivery and how to read the mode out of the logs.

## Reconnecting Gemini

The `gemini` agent (`gemini --acp`) authenticates with a **Google AI
Studio API key** — there is no subscription/OAuth option. Google **ended
consumer "Login with Google" access for the Gemini CLI on 2026-06-18**, so
a Gemini / Google AI Pro subscription cannot drive a headless agent, and
Antigravity's terms forbid third-party tools using its OAuth. This matches
what OpenClaw does (its acpx is the same launcher we use): API key or
Vertex AI, never OAuth. An API key is free to create at
<https://aistudio.google.com/app/apikey> (any Google account); for real
volume, attach a Cloud billing project or use Vertex AI.

The **Reconnect Gemini** card (bottom of the same Reconnect page) takes
a pasted key, validates it live against the Generative Language API, and
stores it as `GEMINI_API_KEY` in the daemon's `$HOME/.gemini/.env`. That
directory is part of the fleet-global credential blob, so each PV-free
worker pulls the key with the same mechanism as the Claude token — no
Kubernetes Secret. Workers must run gemini with
`GEMINI_CLI_TRUST_WORKSPACE=true` (set in the gemini tool's acpx-config
`env:`) so the CLI trusts the clone and loads `~/.gemini/.env`. See
[AI tools](features.md#ai-tools).

An API key bills against its own quota (the API free/pay tier), **not** a
Gemini subscription — the subscription is a consumer product with no
headless-CLI path since the 2026-06-18 change above.

## Repo chats

Every repo detail page (`/repos/<loop>`) carries a **Chat →** link that
opens a private, repo-scoped chat (`/repos/<loop>/chat`). Unlike the
per-issue chat thread, a repo chat is attached to the repository rather
than to a forge issue: it **isn't tied to a forge issue**. Give the chat
an optional title, and each
message is appended to a private, append-only log stored on the daemon's
data volume under
`<dataDir>/<loop>/chats/<chatId>/` — it never leaves the server. Existing
repo chats are listed on the start page so a conversation can be resumed
after a reload.

The agent answers repo chats itself: once you send a message the loop
dispatches a **read-only** run against a fresh checkout of the repository's
head branch. Both ends are near-instant: sending a message wakes the loop to
dispatch the run right away, and when the worker finishes writing its answer
the loop is woken again — running only the chat sweep, not a full reconcile —
so the reply appears within seconds rather than waiting for the next periodic
tick. The run is told not to push a branch, open a pull request, or touch the
tracker — a
repo chat is for exploring and asking questions about the code, not for
kicking off work. One run is in flight per chat at a time; a message sent
while the agent is still replying is folded into its next turn. Repo chats
require the `chat` feature to be enabled for the loop.

While the agent works (a run takes a couple of minutes), the open thread
shows a live **activity strip** instead of sitting silently on your
message: a spinner with the current phase — *starting*, *thinking*,
*running a tool*, or *writing the reply* — and the last few steps the agent
took (the tool calls it ran, a snippet of the reply as it forms). It is a
coarse projection of the run's output stream, refreshed on the same poll
that tails new messages, so the chat never looks stuck.

If a run finishes without a usable reply, the thread records a **system
note that names the cause** rather than a blanket "try again": an expired
credential (an operator must re-authenticate — a resend won't help until
they do), an interrupted worker, a transient timeout, or a clean agent
error (quoted). Only the last three are worth resending.

Access is gated by the same trust boundary as the issue actions: the
signed-in user must have a connected forge identity whose login is in the
repo's `usernames` allowlist.

## Attachments

The new-issue form, the issue **Feedback** (comment) box, and both chat
composers (per-issue and repo chat) carry an **📎 Attach files** button. Pick
one or more files and each is uploaded to the daemon and inserted into the
textarea as markdown — an inline image (`![name](url)`) for PNG/JPEG/GIF/WebP,
a plain link (`[name](url)`) for anything else. The markdown is posted with the
rest of the issue body, comment, or message unchanged, so an attached image
renders inline both in AgentLoop's own views and on the forge.

Files are capped at **5 MB** each (all file types are accepted) and stored
content-addressed under `<dataDir>/attachments/<sha256>/<filename>` — a shared,
cross-loop store, so identical files are only kept once. Each upload returns an
**absolute, public URL** (`/attachments/<sha256>/<filename>`) whose SHA-256 is
an unguessable capability token; the serving route is unauthenticated so the
forge (which fetches the image through GitHub's camo proxy) and the worker pod
can both read it straight from the markdown. This requires the daemon to be
reachable at its public base URL — the same one the "Open in AgentLoop UI"
links use.

Because arbitrary user files are served from the daemon's origin, the serving
route is hardened: every response carries `X-Content-Type-Options: nosniff`,
only the raster image types above are served inline, and everything else —
including SVG and HTML — is forced to download (`Content-Disposition:
attachment`) so an uploaded file can never execute script in the daemon's
origin.

GitHub itself offers no issue-attachment API, so agentloop hosts the file and
embeds a public URL rather than uploading into the forge. Uploading is gated by
the same trust boundary as the issue actions: the signed-in user must have a
connected forge identity whose login is in the loop's `usernames` allowlist.

## API documentation

The Web UI's HTTP API is described by an OpenAPI spec served from the
same origin, unauthenticated:

- `/api/v1/docs` — interactive Swagger UI.
- `/api/v1/openapi.yaml` and `/api/v1/openapi.json` — the raw spec.

See
[`docs/api.md`](https://github.com/guettli/agentloop/blob/main/docs/api.md)
in the repository for the versioning and stability policy.
