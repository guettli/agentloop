# Plan: Alert → report → AI conclusion

Status: proposal (design only — the built-in `alert-report` prompt ships; the
adapter, report generator, live-query tools and instance wiring live outside
agentloop core, in the GitOps repo)

## Problem

When an Alertmanager alert fires we want it **root-caused automatically** and a
conclusion posted, instead of a human paging through Parca, ClickHouse
(otelhouse) and VictoriaMetrics by hand each time. The pipeline the maintainer
wants is:

```
Alertmanager fires
   │  (external adapter)
   ▼
GitHub issue in guettli/gitops   labelled loop/alert-report + alert
   │  (external, non-AI: `gitops report generate`, alert-scoped)
   ▼
factual machine-generated report written into the issue body
   │  (agentloop dispatches the alert-report prompt)
   ▼
AI reviews the report, runs live follow-up queries, posts a conclusion
   │  transitions to loop/alert-report-reviewed
   ▼
(optional) a follow-up loop/code issue for a concrete fix — never a PR here
```

## Key finding: agentloop already ships this pipeline in miniature

The built-in **`monitoring-report`** prompt
([`internal/config/defaults/monitoring-report.md`](../internal/config/defaults/monitoring-report.md))
already reviews a **non-AI, machine-generated report** (built out-of-band by
`gitops report generate`, aggregating VictoriaMetrics, otelhouse/ClickHouse,
Parca and GitHub activity), then has the AI research and conclude — driven
entirely by the `loop/monitoring-report → loop/monitoring-report-reviewed`
label state machine, with no per-tick cron in agentloop core.

This issue reuses that exact machinery. The only deltas are:

1. **Alert-driven ingestion** — an issue per firing alert, not one weekly cron
   report.
2. **A per-incident prompt** — `alert-report`, root-cause-oriented rather than
   weekly-triage-oriented.
3. **Live backend query tools** — the AI phase may run its own follow-up
   queries against Parca / ClickHouse / VictoriaMetrics, not just read the
   pre-baked report.

Because the mechanics are the same, the closest prior design doc is
[`ci-failure-reporting-plan.md`](ci-failure-reporting-plan.md); this doc mirrors
its shape.

## What ships in agentloop (this repo)

### Built-in `alert-report` prompt

[`internal/config/defaults/alert-report.md`](../internal/config/defaults/alert-report.md),
modeled on `monitoring-report.md`:

| Prompt | InputLabel | InProcessLabel | OutputLabel | Concurrency |
|--------|-----------|----------------|-------------|-------------|
| alert-report | `loop/alert-report` | `loop/alert-report-in-process` | `loop/alert-report-reviewed` | 1 |

It fires **only** on issues carrying `loop/alert-report`. It root-causes the
one active alert from the report data, may run live follow-up queries to
confirm or extend, and posts a **conclusion comment** — the deliverable. It is
registered in `config.DefaultNames`, so `configdb.ReseedBuiltinPrompts` inserts
it into every existing repo on the next rollout (no manual per-repo seeding),
and the next tick's `EnsureLabels` creates the `loop/alert-report*` labels.

**No PRs, no code changes** in this phase. When a concrete fix is warranted the
prompt files a follow-up `loop/code` issue and references it from the
conclusion; that fix is a separate, human/agent-driven coding run.

## What lives outside agentloop (the GitOps repo / instance)

These are deliberately **not** agentloop core changes — they mirror how the
`monitoring-report` report generator and coding-agent config already live
outside the daemon.

### 1. Alertmanager → issue adapter (external)

A small webhook receiver maps a firing alert to a GitHub issue in
`guettli/gitops`:

- **Title** derived from the alert so re-firing dedups rather than spams — e.g.
  `Alert: <alertname> [<severity>]`.
- **Body** = the raw alert payload (labels, the `for`/active window, target).
- **Labels** = `loop/alert-report` plus a non-`loop/` `alert` marker.
- **Dedup** by the stable title + the `alert` marker, mirroring how
  `checkCIWorkflows` dedups CI-failure trackers on title + `ci-failure` marker
  (`internal/loop/loop.go`). The `alert` marker stays outside the `loop/`
  namespace so it survives the InputLabel → InProcessLabel → OutputLabel
  transitions.
- The issue author must be in the loop's allowlist.

It can create the issue via the forge API directly or via the `/api/v1` `act`
token ([`api.md`](api.md)). No agentloop core code.

### 2. Report generator (external, non-AI, out-of-band)

Extend `gitops report generate` with an **alert-scoped** mode: given an alert
issue, gather the parcareport / otelhousereport / VictoriaMetrics slices for
the alert's window and target, and write that factual report into the issue
body **before** the AI phase runs. Its config lives in the GitOps repo and it
runs with its own credentials, exactly like the weekly monitoring-report
generator.

### 3. Live query tools for the AI phase

The AI phase needs *live* read access to confirm or extend the report. agentloop
has no MCP/tool-config field of its own, so the query tools are wired at the
**acpx / agent layer**, via the same per-repo acpx-config
(`globalArgs` / `promptArgs` / `env` / `tools:`) that coding agents already use
— see [AI tools](features.md#ai-tools). The tools point at Parca, ClickHouse
(otelhouse) and VictoriaMetrics.

**Credentials note.** Because the AI phase now needs live query access, the
worker Pod must receive **read-only** observability credentials as Kubernetes
Secrets — see [Injecting secrets into workers](../KUBERNETES.md#injecting-secrets-into-workers)
and [worker secrets](worker-secrets.md). This is a deliberate, tightly-scoped,
read-only exception: the query endpoints must not allow writes or deletes. The
out-of-band report generator still runs separately with its own credentials.

## Instance wiring (the GitOps loop)

On the `guettli/gitops` loop:

1. Ensure the loop watches the repo (the `alert-report` prompt reaches it
   automatically via `ReseedBuiltinPrompts`).
2. Create the `loop/alert-report*` labels (auto-created on first tick) and the
   `alert` marker label.
3. Set the acpx-config `tools:` / `env:` for the live Parca / ClickHouse /
   VictoriaMetrics query tools.
4. Deploy the Alertmanager adapter and the alert-scoped report generator.
5. Inject the **read-only** observability Secrets into the worker.

## Testing

- **agentloop core:** a defaults round-trip / parse test for `alert-report`
  (labels, front-matter, and the "no PR / conclusion is the deliverable"
  guidance present) — see `internal/config/defaults_test.go`. The reseed tests
  in `internal/configdb/reseed_test.go` iterate `DefaultNames`, so they cover
  the new prompt's insert-missing path automatically.
- **GitOps repo:** dedup-by-title+marker test for the adapter; issue created
  with the correct labels and body.

## Open questions

- Title scheme granularity — one issue per alertname+severity, or per
  alertname+instance? (Start with alertname+severity so a flapping alert on one
  target updates a single issue.)
- Should the conclusion auto-resolve when the alert clears, or always leave the
  reviewed issue for a human to close? (Lean: leave it; a human closes.)
