# OpenSRE in agentloop

Status: shipped (issue #1166). The alert receiver, the traditional summarizer
and the `sre` prompt all live in agentloop core; the live query tools the agent
uses ride on the existing per-repo agent configuration.

## What it does

This is the "basics of OpenSRE" pipeline: a firing Prometheus alert is
root-caused automatically and turned into a pull request ready for human
review — or, when no code change is warranted, an evidence-linked conclusion.

```
Prometheus Alertmanager fires
   │  POST /alerts/<loop>            (in-tree receiver, secret-authenticated)
   ▼
traditional summarizer              (internal/alert, no AI)
   │  raw payload → factual issue body
   ▼
GitHub issue in the GitOps repo     labelled loop/sre + sre-alert (dedup marker)
   │  agentloop dispatches the sre prompt
   ▼
sre agent root-causes the alert     (live query tools wired at the agent layer)
   │
   ├─ concrete fix   → opens a PR (GitOps manifest / alerting rule / app fix)
   │                   → loop/sre-ci-pending (CI gate) → loop/sre-reviewed
   └─ no code change → posts a conclusion + `<!-- loop-route: no-fix -->`
                        → loop/sre-reviewed
```

It reuses machinery agentloop already ships: the issue → agent → PR flow (the
`code` prompt), the detect → create-labelled-issue → dedup shape
(`checkCIWorkflows`), the inbound-HTTP + secret-verify receiver (`POST
/webhooks/<loop>`), and the machine-report → agent pattern
(`monitoring-report`). It is the PR-capable superset of the RCA-only
`alert-report` prompt (issue #1247, see [alert → conclusion](alert-to-conclusion.md)).

## Enabling it

The receiver is **off by default** and opted into per loop:

1. Set `sreAlertsEnabled: true` on the loop that watches your **GitOps repo**
   (the loop runs on a single checkout of the GitOps repo; the agent clones the
   application repo itself when a fix belongs there).
2. Set a `webhookSecret` on the loop (or rely on the daemon-wide default). The
   alert receiver authenticates with the **same** secret as the forge webhook —
   no separate secret to manage.
3. On the next tick agentloop ensures the `loop/sre*` labels and the `sre-alert`
   dedup marker exist on the forge (the `sre` prompt is a built-in, reseeded
   into every repo).

## Configuring Alertmanager

Point an Alertmanager receiver at the endpoint and pass the secret as a bearer
token:

```yaml
receivers:
  - name: agentloop-sre
    webhook_configs:
      - url: https://<agentloop-host>/alerts/<loop>
        http_config:
          authorization:
            type: Bearer
            credentials: <the loop's webhookSecret>
```

The receiver responds:

| Code | Meaning |
|------|---------|
| 202  | Alert accepted; the issue was created/updated and the loop woken. |
| 400  | Body is not a valid Alertmanager payload (bad JSON, no alerts, no alertname). |
| 401  | Missing or wrong bearer token, or no secret configured for the loop. |
| 404  | Unknown loop. |
| 503  | The receiver is disabled (read-only serve) or the loop has not opted in. |

A `status: resolved` delivery comments on the open issue and leaves it open for
a human to close; it never auto-closes.

## The traditional summarizer

`internal/alert` renders the raw Alertmanager payload — alertname, severity,
labels, annotations, the firing window and target, per-alert fingerprints and
generator links — into a deterministic, factual issue body. This is the
"traditional code executes and provides a summary" step: no AI runs before the
agent, and the summary alone is a valid, self-contained brief.

Enrichment (running alert-scoped `parcareport` / `otelhousereport` / a
VictoriaMetrics slice and appending their output) is supported through an
optional `alert.Enricher` extension point. By default agentloop wires no
enricher: the summary is the raw payload and the `sre` agent gathers live data
itself via the query tools configured at the agent layer (the same per-repo
acpx configuration coding agents use — see [AI tools](features.md#ai-tools)).
Because the agent needs live read access, the worker must receive **read-only**
observability credentials — see
[Injecting secrets into workers](../KUBERNETES.md#injecting-secrets-into-workers).

## Dedup

Issues are keyed on a deterministic title, `Alert: <alertname> [<severity>]`,
found via the `sre-alert` marker label. A re-firing group comments on the
existing open issue instead of opening a second one — the same title+marker
dedup `checkCIWorkflows` uses for CI-failure trackers. The marker lives outside
the `loop/` namespace so it survives the `loop/sre → loop/sre-in-process →
loop/sre-reviewed` transitions.

## Outcomes

The `sre` prompt ([`internal/config/defaults/sre.md`](../internal/config/defaults/sre.md))
tells the agent to anchor to the alert window/target, confirm or extend the
summary with its own follow-up queries, ground every claim in a quoted metric /
log / span / profile frame, and then either open a focused PR or post a
conclusion. The PR path gates on CI (`loop/sre-ci-pending`) exactly like the
`code` prompt; the conclusion path uses the `no-fix` route to reach
`loop/sre-reviewed` without waiting for a PR.

## Out of scope for the basics

PII/identifier masking, auto-remediation without human review, first-class
in-tree datasource clients (the agent uses the existing external tools),
multi-repo credential plumbing (the agent clones the code repo itself), and
scored RCA/eval suites.
