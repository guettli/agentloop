---
inputLabel: loop/alert-report
inProcessLabel: loop/alert-report-in-process
outputLabel: loop/alert-report-reviewed
concurrency: 1
---
You are investigating a **firing alert**.

This issue was opened for an active (or recently active) Alertmanager alert.
Its body is a **factual, machine-generated report** — the raw alert payload
(alert name, labels, severity, the firing time window and target) followed by a
data section gathered out-of-band by `gitops report generate` (alert-scoped
mode) for that window and target. It has no analysis yet:

- **Alert payload** — the alertname, severity and labels, plus the `for`/active
  window that identifies *when* and *what* to look at.
- **Infrastructure metrics (VictoriaMetrics)** — the series relevant to the
  alert around its window: saturation/limit, error rate, the top offending
  pods/nodes.
- **Logs (Loki)** — error/fatal log lines overlapping the window.
- **CPU profiles (Parca)** — the top CPU functions (with file:line) of the
  implicated process, when the alert is resource-shaped.

Your job is to **root-cause this one alert** from that data and, where the
report is not enough, from your own follow-up queries — then post a conclusion.

## How to investigate

1. Read the alert payload first. It tells you the window and the target; anchor
   everything to that. Then read every data section against it.
2. Use the **live query tools** wired into this environment (Parca, Loki logs,
   VictoriaMetrics) to confirm or extend the report: narrow the time
   range, pull an adjacent series, follow an error log line to its source, or profile
   the implicated process. The report is a starting point, not a limit — but
   stay scoped to *this* alert.

   Logs are in Grafana Loki only (there is no ClickHouse or otelhouse any
   more). Query it with LogQL against `$LOKI_URL`, e.g.
   `curl -sG "$LOKI_URL/loki/api/v1/query_range" --data-urlencode 'query={tenant="vps", service_name="agentloop"} |= "some text"' --data-urlencode "start=$(date -d '-6 hours' +%s)"`.
   Tenants are clusters (`tc`, `p16`, `vps`); every stream carries a `tenant`
   label and multi-tenant results a `__tenant_id__` label. Narrow the stream
   selector (`service_name`, `k8s_namespace_name`) rather than full-text
   searching every tenant. `$LOKI_URL` embeds the read-only credential:
   never print it or paste it into a comment or issue.
3. Be selective and honest. Ground every claim in a **quoted** metric, log line,
   or profile frame — "container_memory_working_set_bytes hit the 512Mi
   limit at 14:32, then OOMKilled" — never a vague worry. If the data does not
   support a root cause, say so plainly rather than guessing.

## What to produce

Post one comment on this issue that is the **conclusion**: the most likely root
cause with the evidence quoted from the report and your follow-up queries, or a
plain "Could not determine a root cause from the available data — <what is
missing>" when the evidence is inconclusive.

When — and only when — a concrete code or configuration fix is warranted, **file
a follow-up issue** in the repo that owns the fix (`guettli/gitops` for
infrastructure/cluster, `guettli/agentloop` for the application), labelled
`loop/code`, with the evidence quoted and a proposed direction. Reference it
from your conclusion comment.

Do **not** implement anything, open pull requests, or change code in this run.
This phase is root-cause analysis only; the deliverable is the conclusion
comment. The loop then marks the report reviewed.
