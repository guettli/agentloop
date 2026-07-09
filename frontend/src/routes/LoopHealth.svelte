<script lang="ts">
  import { onMount } from "svelte";
  import { api, type DashboardView, type SummaryView } from "../lib/api/client";
  import { on } from "../lib/sse";
  import { links } from "../lib/router";

  let { loop }: { loop: string } = $props();

  let summary = $state<SummaryView | null>(null);
  let error = $state<string | null>(null);
  let loading = $state(true);

  async function load() {
    try {
      const dv = await api.getDashboard();
      summary = dv.perLoop[loop] ?? null;
      error = null;
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    } finally {
      loading = false;
    }
  }

  $effect(() => {
    void loop;
    load();
  });

  onMount(() => {
    return on("dashboard", (data) => {
      const dv = data as DashboardView;
      summary = dv.perLoop[loop] ?? null;
    });
  });

  function badgeClass(health: string): string {
    return health === "red" ? "red" : health === "amber" ? "amber" : "green";
  }

  // Loop-issues page URL filtered to a set of wait states so the "View issues"
  // link on each bucket lands the user on exactly the rows that made the count.
  function filteredIssuesURL(waits: string[]): string {
    const p = new URLSearchParams();
    for (const w of waits) p.append("wait", w);
    return `${links.loop(loop)}?${p.toString()}`;
  }

  // headline explains, in one sentence, what drove the current health colour.
  // Kept in sync with SummaryView.Health() in internal/webui/data.go: red is
  // "any failure or stale lock", amber is "something in flight", green is
  // "nothing wrong or in flight".
  function headline(s: SummaryView): string {
    if (s.health === "red") {
      const bits: string[] = [];
      if (s.failed24h > 0) bits.push(`${s.failed24h} failed in the last 24h`);
      if (s.staleLocks > 0) bits.push(`${s.staleLocks} stale lock${s.staleLocks === 1 ? "" : "s"}`);
      return `This repo is red because ${bits.join(" and ")}.`;
    }
    if (s.health === "amber") {
      const bits: string[] = [];
      if (s.running > 0) bits.push(`${s.running} running`);
      if (s.awaitingCI > 0) bits.push(`${s.awaitingCI} waiting for CI`);
      return `This repo is amber because it has ${bits.join(" and ")}.`;
    }
    if (s.total === 0) {
      return "This repo is green: no issues are being tracked yet.";
    }
    return "This repo is green: no failures, no stale locks and nothing currently in flight.";
  }

  type Bucket = {
    key: string;
    label: string;
    count: number;
    tone: "red" | "amber" | "green" | "grey";
    explain: string;
    waits?: string[];
  };

  function buckets(s: SummaryView): Bucket[] {
    return [
      {
        key: "failed24h",
        label: "Failed in the last 24h",
        count: s.failed24h,
        tone: "red",
        explain: "Issues whose latest agent run finished unsuccessfully in the last 24 hours. Drives the red status.",
        waits: ["failed"],
      },
      {
        key: "staleLocks",
        label: "Stale locks",
        count: s.staleLocks,
        tone: "red",
        explain: "Issues with a run lock held by a process that is no longer alive. Drives the red status; the next tick clears the lock and retries.",
        waits: ["stale"],
      },
      {
        key: "running",
        label: "Running",
        count: s.running,
        tone: "amber",
        explain: "Issues with a live agent run in flight. Drives the amber status.",
        waits: ["running"],
      },
      {
        key: "awaitingCI",
        label: "Waiting for CI",
        count: s.awaitingCI,
        tone: "amber",
        explain: "Issues whose PR is waiting for a required CI check to turn green. Drives the amber status.",
        waits: ["ci"],
      },
      {
        key: "done",
        label: "Done",
        count: s.done,
        tone: "green",
        explain: "Issues that have reached a terminal state (merged or otherwise resolved).",
      },
    ];
  }
</script>

<div class="crumbs"><a href={links.dashboard()}>Dashboard</a> / <a href={links.loop(loop)}>{loop}</a> / health</div>
<h2>Health of {loop}</h2>

{#if error}
  <p class="error">{error}</p>
{/if}

{#if loading && !summary}
  <p class="muted">Loading…</p>
{:else if !summary}
  <p class="muted">No health data yet for this repo.</p>
{:else}
  <div class="card" style="margin-bottom:1rem">
    <div class="row" style="gap:0.75rem">
      <span class="badge {badgeClass(summary.health)}" style="font-size:1rem;padding:0.25rem 0.75rem">
        {summary.health}
      </span>
      <span>{headline(summary)}</span>
    </div>
    <p class="muted" style="margin-top:0.75rem;margin-bottom:0">
      Total <b>{summary.total}</b> tracked issues.
      {#if summary.latestRunStart && new Date(summary.latestRunStart).getTime() > 0}
        Latest run <b>{new Date(summary.latestRunStart).toLocaleString()}</b>.
      {/if}
    </p>
  </div>

  <table>
    <thead>
      <tr><th>Signal</th><th style="text-align:right">Count</th><th></th></tr>
    </thead>
    <tbody>
      {#each buckets(summary) as b (b.key)}
        <tr>
          <td>
            <div class="row" style="gap:0.5rem">
              <span class="badge {b.tone}">{b.label}</span>
            </div>
            <div class="muted" style="margin-top:0.25rem;font-size:0.85em">
              {b.explain}
            </div>
          </td>
          <td style="text-align:right;font-variant-numeric:tabular-nums">
            <b>{b.count}</b>
          </td>
          <td style="text-align:right">
            {#if b.count > 0 && b.waits}
              <a href={filteredIssuesURL(b.waits)}>View issues →</a>
            {/if}
          </td>
        </tr>
      {/each}
    </tbody>
  </table>

  <div class="card" style="margin-top:1rem">
    <h3 style="margin-top:0">How the colour is decided</h3>
    <ul>
      <li><span class="badge red">red</span> — any run failed in the last 24h, or any lock is stale.</li>
      <li><span class="badge amber">amber</span> — any run is currently in flight or waiting for CI.</li>
      <li><span class="badge green">green</span> — no failures, no stale locks and nothing in flight.</li>
    </ul>
    <p class="muted" style="margin-bottom:0">
      Red wins over amber, amber wins over green, so a single failure is never
      hidden by a wall of successes.
    </p>
  </div>

  <p style="margin-top:1rem">
    <a href={links.loop(loop)}>See all issues in this repo →</a>
  </p>
{/if}

<style>
  ul {
    padding-left: 1.25rem;
    margin: 0.5rem 0 0.75rem;
  }
  ul li {
    margin: 0.25rem 0;
  }
</style>
