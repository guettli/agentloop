# Agent Loop — Design Plan

Scoped to four decisions: the Issue-Tracker as the issue system of record, single-tenant v1,
ephemeral Job-per-run for acpx, and CRD-based identity for passkeys.

## 1. What we're building

A Kubernetes operator + web UI (both Go) that watches the Issue-Tracker for triggered issues and,
for each one, spins up an ephemeral pod running **acpx** to drive a coding agent against the repo,
then delivers the result back to the tracker. **What a run produces is configurable** — opening a
**pull request** is the default outcome, but a run can instead comment/answer on the issue, push a
branch or patch without a PR, or post an analysis/triage result. Different teams want different
things, so the outcome is a property of the run (carried on the `AgentProfile`, overridable per
`Repository` trigger) rather than hard-wired. Everything configurable is a CRD; the web UI is
passkey-gated.

**Planned Issue-Tracker support:**

- GitHub
- Forgejo / Codeberg
- Jira (later) — issue source only; pairs with a code host for PRs (see §2)

```
Issue-Tracker          Agent Loop control plane (Go)              Runner (ephemeral)
┌───────────┐  webhook ┌─────────────────────────────────┐ creates ┌──────────────────┐
│  issue    │─────────▶│ webhook receiver                │─Job────▶│ Pod: acpx +      │
│  labeled  │          │   → renders prompt              │         │ agent CLI + git  │
│ "agent"   │          │   → creates AgentRun CR         │         │  clone→run→PR    │
└───────────┘          │ controller (controller-runtime) │◀────────│ termination msg  │
        ▲              │   AgentRun → Job → status       │  result │ {prURL,sha,...}  │
        │  PR/comment  │ web UI + passkey auth           │         └──────────────────┘
        └──────────────│   (templ + htmx, go:embed)      │
                       └─────────────────────────────────┘
```

Why ephemeral wins here: stateless, scales to zero, no PVC lifecycle, and each run gets a clean
sandboxed workspace (`emptyDir`). acpx's persistent-session features aren't needed when the system
of record is the external tracker — the issue + comment thread *is* the durable state.

## 2. CRDs needed

Six core, one optional. Single-tenant, so install-namespaced except identity (cluster-scoped,
since auth is global to the install).

| CRD | Scope | Purpose |
|---|---|---|
| **IssueTracker** | namespaced | A connection to an issue tracker: type (github/forgejo), baseURL, App/installation creds (`SecretRef`), webhook HMAC secret. For github/forgejo the tracker *also* hosts the code + PRs, so PRs land back here; a separate code-host/PR target for non-git trackers (Jira) is deferred — see note below. |
| **Repository** | namespaced | A managed repo: `issueTrackerRef`, owner/name, defaultBranch, **trigger rules** (labels e.g. `agent-loop`, comment command e.g. `/agent`, which events), default `agentProfileRef`, PR settings (branch prefix, base, draft?). |
| **AgentProfile** | namespaced | Reusable agent config: which ACP agent (claude/codex/pi/custom), model, runner image, acpx settings (permissions, allowed tools, fs/terminal sandbox), API-key `SecretRef`, resources, timeout. |
| **AgentRun** | namespaced | One execution. The reconciled unit. Spec: `repositoryRef`, resolved `agentProfileRef`, issue snapshot (provider/number/url/title/body), rendered prompt, trigger metadata. Status: phase, `jobRef`, podRef, result (prURL/branch/sha/summary), conditions, retryCount. |
| **User** | cluster | Identity: username, displayName, email, roles (admin/operator/viewer), disabled. |
| **WebAuthnCredential** | cluster | One passkey: `userRef`, credentialID, COSE publicKey, signCount, aaguid, transports, nickname. Status: lastUsedAt. |
| *AgentLoopConfig* (optional) | cluster | Singleton install config: web UI base URL, WebAuthn RP ID + name + allowed origins, default profile, session settings. |

Note there is **no Issue CRD** — that's deliberate, per the "sync from tracker" choice. The issue
lives in the Issue-Tracker; `AgentRun.spec.issue` is just a snapshot/reference.

**Issue source vs. code host:** today `IssueTracker` plays both roles — for GitHub and
Forgejo/Codeberg the system that holds the issue also hosts the git repo and PRs, so PRs land back
on the same host. A pure issue tracker that doesn't host code (Jira) breaks that 1:1: you'd file the
issue in Jira but open the PR on a git forge. We're **deferring** that split — when Jira lands,
`IssueTracker` gains a separate code-host reference (where PRs go); for github/forgejo it stays
self-referential. v1 keeps the single `IssueTracker`.

## 3. Cardinality

```
AgentLoopConfig ── 1 per cluster (singleton)

IssueTracker 1 ─────< N Repository          (one GitHub-App install serves many repos)
AgentProfile 1 ─────< N Repository          (repo's default profile; profiles are shared)
AgentProfile 1 ─────< N AgentRun            (resolved profile per run)
Repository 1 ───────< N AgentRun            (each triggered issue, plus retries/follow-ups)

(external Issue) 1 ─< N AgentRun            (an issue can run many times: retry, /agent again,
                                             new comment) — Issue is NOT a CRD

AgentRun 1 ──── 1 Job ──── 1 Pod            (strictly one ephemeral pod per run)

User 1 ─────────< N WebAuthnCredential      (laptop + phone + security key)
User N ─ ─ ─ ─ ─ ~ AgentRun                 (soft attribution only: who clicked "re-run" in
                                             the UI, stored as a label — most runs originate
                                             from a webhook, not a logged-in user)
```

The load-bearing relationships: **IssueTracker→Repository→AgentRun** is the config-to-runtime
spine, and **AgentRun↔Job↔Pod is strictly 1:1:1** (that's what makes ephemeral reasoning clean).
The many-runs-per-issue relation is why retries/follow-ups don't need an Issue CRD — each is just
a new AgentRun pointing at the same issue URL.

## 4. How acpx runs in the pod

The controller reconciles each `AgentRun` into a `batchv1.Job` (one pod, `restartPolicy: Never`,
`activeDeadlineSeconds` = profile timeout, `emptyDir` workspace). The runner image bundles acpx +
the agent CLI + git. Entrypoint:

1. Clone repo (creds from mounted Secret), create work branch.
2. `acpx <agent> --file /prompt` (prompt rendered by the control plane from issue
   title/body/comments). Use acpx's permission controls + cwd sandbox to constrain fs/terminal.
3. On success: commit, push branch, open PR via provider API; on failure: comment back.
4. Write structured result JSON (`{outcome, prURL, branch, sha, summary}`) to `/dev/termination-log`.

**Status feedback without giving pods CRD write access:** the controller owns the Job, watches it,
and reads `pod.status.containerStatuses[].state.terminated.message` (the termination log, 4 KB) to
populate `AgentRun.status`. This keeps runner RBAC at zero — better blast radius than letting
runners patch CRDs. Live progress = controller streams pod logs to the UI.

## 5. Serving the web UI

- **Single Go binary**, two run-modes (`controller`, `web`) sharing the CRD client. Deploy as two
  Deployments: controller (1 replica, leader-elected) and web (N replicas). For a true MVP, one
  combined Deployment is fine.
- **Server-rendered Go**: `templ` components + `htmx` for interactivity, assets via `go:embed` —
  no separate JS build, no SPA. The UI reads/writes CRDs through the API server using the web pod's
  ServiceAccount (RBAC-scoped), and streams pod logs for live run views.
- **Exposure**: `Service` → `Ingress` (or Gateway API) with TLS via cert-manager, on a **stable
  hostname** — required because WebAuthn's RP ID is bound to the domain.
- The same ingress hosts the **webhook receiver** path (`/webhooks/{provider}`), which validates
  the HMAC signature against `IssueTracker`'s secret before creating an `AgentRun`. (Add a polling
  reconciler as a fallback for clusters that can't receive inbound webhooks.)

## 6. AuthN via passkeys

- Library: `github.com/go-webauthn/webauthn`.
- **Registration**: bootstrap the first admin via a one-time token (printed in controller logs / a
  Secret). Admins invite further `User`s; each user registers one or more passkeys → stored as
  `WebAuthnCredential` CRDs.
- **Login**: WebAuthn assertion → server-side session (signed, HttpOnly, Secure cookie). signCount
  updated on the credential's status each login (replay defense).
- **Session store**: in-memory is fine for single web replica; for N replicas use a shared store
  (e.g. a `Secret`-backed or Redis store) — flag this when we scale out.
- **Authorization**: `User.spec.roles` gates UI actions (viewer reads runs; operator
  triggers/re-runs; admin manages CRDs/users).
- RP ID / origins come from `AgentLoopConfig`. HTTPS is mandatory (covered by the cert-manager TLS
  above).

## 7. Go stack

- **Operator/CRDs**: Kubebuilder + controller-runtime.
- **Web**: `net/http` (+ chi), templ, htmx, go:embed.
- **Auth**: go-webauthn.
- **k8s access**: client-go via controller-runtime client.
- **Providers**: go-github + a Forgejo/Codeberg client, behind a small `Provider` interface (issues,
  comments, PRs, webhook verification).

## 8. Suggested phasing

1. **CRDs + operator skeleton**: IssueTracker, Repository, AgentProfile, AgentRun; AgentRun→Job
   reconcile with a stub runner.
2. **Runner image + GitHub provider**: clone→acpx→PR, termination-log result, webhook→AgentRun.
3. **Web UI (unauthenticated, internal)**: list repos/runs, live logs, re-run.
4. **Passkey auth**: User/WebAuthnCredential CRDs, registration/login, RBAC.
5. **Forgejo/Codeberg provider, polling fallback, hardening** (NetworkPolicy, secret handling, retries).

## Open questions before build

1. **Trigger semantics** — confirm the default: issue labeled `agent-loop` *and/or* a `/agent`
   comment? Should re-labeling or new comments spawn follow-up runs (resume context) or always a
   fresh run?
2. **Provider auth** — GitHub **App** (installation-scoped creds + native webhooks, recommended)
   vs PAT? Forgejo/Codeberg equivalent?
3. **Default agent** — Claude as the default ACP agent in v1, others opt-in via AgentProfile?
4. **GitHub vs Forgejo order** — build GitHub first, Forgejo/Codeberg second?
5. **Concurrency limits** — cap concurrent runs per Repository / per cluster? (affects controller +
   a possible queue field on AgentRun)
6. **Secrets** — plain k8s Secrets for git + agent API keys in v1, or External Secrets /
   sealed-secrets from the start?
