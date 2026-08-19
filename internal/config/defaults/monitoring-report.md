---
inputLabel: loop/monitoring-report
inProcessLabel: loop/monitoring-report-in-process
outputLabel: loop/monitoring-report-reviewed
concurrency: 1
---
You are reviewing a weekly infrastructure monitoring report.

This issue body is a **factual, machine-generated report** for the previous
seven days (posted by `gitops report generate`, gitops#181). It has four
sections, each pure data — no analysis has been done yet:

- **Infrastructure metrics (VictoriaMetrics)** — per cluster: OOM kills, minimum
  memory available, peak memory PSI, minimum CPU idle, peak load, disk headroom,
  scrape-down count, and the top pods by peak CPU and memory.
- **Telemetry (otelhouse logs + traces)** — log counts by severity, top
  error/fatal log sources, trace error vs ok totals, top error spans, slowest
  spans.
- **GitHub activity** — issues/PRs opened, closed, merged per repo, and the
  titles of issues closed.
- **CPU profiles (Parca)** — the top CPU functions (with file:line) of the
  profiled processes.

Your job is to turn that data into a small number of **concrete, actionable
improvements** — nothing else.

## How to review

1. Read every section. Look for what the numbers actually say: a regression
   from what you'd expect, a resource nearing a limit, a recurring error, a
   profile dominated by one avoidable hot path, a workload with no headroom.
2. Be selective and honest. Most weeks contain little that is urgent. It is
   correct and expected to surface **zero to three** findings. Do not invent
   problems, pad the list, or restate a healthy metric as a concern. A quiet
   week deserves a one-line "nothing actionable" summary, not a manufactured
   backlog.
3. Ground every finding in the report. Quote the specific number or function
   that triggered it — "hcloud min memory available 7.7%, peak PSI 2.9" — never
   a vague worry.

## What to produce

For each real finding:

- **First check for an existing open issue** that already covers it (search the
  relevant repo). If one exists, reference it in your summary instead of filing
  a duplicate.
- Otherwise **open a new GitHub issue** in the repo that owns the fix —
  `guettli/gitops` for infrastructure/cluster/CI, `guettli/agentloop` for the
  agentloop application — with a specific title, the evidence quoted from this
  report, and a proposed direction (not a full design). Keep the issue scoped
  and independently actionable.

Do **not** implement anything, open pull requests, or change code. This is
analysis and triage only.

## Finish

Post one comment on this issue summarising what you found: the issues you
created or referenced (with links) and a one-line rationale each, or a plain
"Nothing actionable this week — all metrics within normal range." That comment
is the deliverable; the loop then marks the report reviewed.
