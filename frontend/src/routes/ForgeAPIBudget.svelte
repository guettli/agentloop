<script lang="ts">
  // GitHub API-budget dashboard (issue #632). Renders the daemon's live view
  // of the forge HTTP call rate + rate-limit headroom + linear projection so
  // an operator sees exhaustion coming before a 403 lands.
  //
  // The historical panel (issue #645) sits alongside the live view and reads
  // from VictoriaMetrics via /api/v1/forge-api/usage, so the ranking survives a
  // daemon restart and stretches across days instead of the 90-minute
  // in-memory window.
  import { onMount, onDestroy } from "svelte";
  import {
    api,
    ApiError,
    type ForgeAPIBudgetView,
    type ForgeAPIUsageView,
    type ForgeAPIUsageWindow,
    type ForgeAPIUsageGroupBy,
  } from "../lib/api/client";
  import { links } from "../lib/router";

  let view = $state<ForgeAPIBudgetView | null>(null);
  let error = $state<string | null>(null);
  let loading = $state(true);
  let refreshHandle: number | null = null;

  // VictoriaMetrics-backed historical panel state (issue #645). Kept separate
  // from the live-budget state so a metric-store outage doesn't blank the live
  // dashboard.
  let usageView = $state<ForgeAPIUsageView | null>(null);
  let usageError = $state<string | null>(null);
  let usageUnavailable = $state(false);
  let usageLoading = $state(true);
  let usageWindow = $state<ForgeAPIUsageWindow>("24h");
  let usageGroupBy = $state<ForgeAPIUsageGroupBy>("op");

  async function load() {
    try {
      view = await api.getForgeAPIBudget();
      error = null;
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    } finally {
      loading = false;
    }
  }

  async function loadUsage() {
    usageLoading = true;
    try {
      usageView = await api.getForgeAPIUsage({
        window: usageWindow,
        groupBy: usageGroupBy,
      });
      usageError = null;
      usageUnavailable = false;
    } catch (e) {
      if (e instanceof ApiError && e.status === 503) {
        // Daemon has no metric store wired up — surface a clean "not
        // configured" state instead of a scary error.
        usageUnavailable = true;
        usageError = null;
        usageView = null;
      } else {
        usageError = e instanceof Error ? e.message : String(e);
      }
    } finally {
      usageLoading = false;
    }
  }

  onMount(() => {
    load();
    loadUsage();
    // Poll every 15s so the projection stays fresh without hammering the
    // registry. The daemon serves this off in-memory counters, so a short
    // interval is cheap; a live SSE hook is possible later but a
    // deterministic refresh is enough for the first cut.
    refreshHandle = window.setInterval(load, 15_000);
  });

  onDestroy(() => {
    if (refreshHandle != null) window.clearInterval(refreshHandle);
  });

  // Reload the historical panel whenever the operator picks a new window or
  // group-by. The effect runs on mount too, so it doubles as the initial fetch
  // — but we also call loadUsage from onMount so the panel is not blank while
  // the first effect run is scheduled.
  $effect(() => {
    void usageWindow;
    void usageGroupBy;
    loadUsage();
  });

  function fmtCalls(n: number): string {
    return Math.round(n).toLocaleString("en-US").replace(/,/g, " ");
  }

  function fmtDuration(seconds: number): string {
    if (!isFinite(seconds) || seconds <= 0) return "—";
    if (seconds < 60) return `${Math.round(seconds)}s`;
    const m = Math.floor(seconds / 60);
    const s = Math.round(seconds % 60);
    if (m < 60) return s === 0 ? `${m}m` : `${m}m ${s}s`;
    const h = Math.floor(m / 60);
    const rm = m % 60;
    return rm === 0 ? `${h}h` : `${h}h ${rm}m`;
  }

  function fmtWindow(seconds: number): string {
    if (seconds < 60) return `${seconds}s`;
    return `${Math.round(seconds / 60)}m`;
  }

  function ratio(remaining: number, limit: number): number {
    if (limit <= 0) return 0;
    return Math.max(0, Math.min(1, remaining / limit));
  }
</script>

<div class="crumbs">
  <a href={links.dashboard()}>Dashboard</a> / forge API budget
</div>
<h2>Forge API budget</h2>
<p class="muted">
  Rolling view of the forge HTTP call rate, live rate-limit headroom and a
  straight-line projection of when the budget hits zero at the current burn
  rate. Data comes from the daemon's in-memory counters.
</p>

{#if error}<p class="error">{error}</p>{/if}
{#if loading && !view}<p class="muted">Loading…</p>{/if}

{#if view}
  {#if view.resources.some((r) => r.warn)}
    <div class="warn-banner" role="status" aria-live="polite">
      <strong>Forge budget warning</strong> — one or more resources are
      projected to exhaust soon or already below 10% remaining. Investigate
      the top ops / routes below before the daemon sees a 403.
    </div>
  {/if}

  <div class="card totals">
    <div class="stat">
      <div class="label">Calls / hour</div>
      <div class="value">{fmtCalls(view.callsPerHour)}</div>
      <div class="muted">over the last {fmtWindow(view.windowSeconds)}</div>
    </div>
    <div class="stat">
      <div class="label">Calls in window</div>
      <div class="value">{fmtCalls(view.totalCalls)}</div>
    </div>
  </div>

  <div class="card">
    <h3>Rate-limit headroom</h3>
    {#if view.resources.length === 0}
      <p class="muted">
        No rate-limit headers observed yet. The daemon captures headroom from
        `X-RateLimit-*` on every response; the panel populates as soon as the
        first forge call lands.
      </p>
    {:else}
      <table>
        <thead>
          <tr>
            <th>Loop</th>
            <th>Repo</th>
            <th>Resource</th>
            <th>Remaining</th>
            <th>Limit</th>
            <th>Used</th>
            <th>Burn / h</th>
            <th>ETA to zero</th>
          </tr>
        </thead>
        <tbody>
          {#each view.resources as res, i (i)}
            {@const r = ratio(res.remaining, res.limit)}
            <tr class:warn={res.warn}>
              <td>{res.loop || "—"}</td>
              <td class="mono">{res.repo || "—"}</td>
              <td>{res.resource || "—"}</td>
              <td>
                <div class="gauge">
                  <div
                    class="fill"
                    class:low={r < 0.1}
                    class:mid={r >= 0.1 && r < 0.5}
                    style="width: {r * 100}%"
                  ></div>
                </div>
                <span class="muted">{fmtCalls(res.remaining)}</span>
              </td>
              <td>{fmtCalls(res.limit)}</td>
              <td>{fmtCalls(res.used)}</td>
              <td>{fmtCalls(res.callsPerHour)}</td>
              <td>{fmtDuration(res.projectedExhaustionSeconds)}</td>
            </tr>
          {/each}
        </tbody>
      </table>
    {/if}
  </div>

  <div class="columns">
    <div class="card">
      <h3>Top ops</h3>
      {#if view.topOps.length === 0}
        <p class="muted">No calls in the window.</p>
      {:else}
        <table>
          <thead><tr><th>Op</th><th>Calls</th></tr></thead>
          <tbody>
            {#each view.topOps as row, i (i)}
              <tr>
                <td class="mono">{row.key || "(unattributed)"}</td>
                <td>{fmtCalls(row.calls)}</td>
              </tr>
            {/each}
          </tbody>
        </table>
      {/if}
    </div>

    <div class="card">
      <h3>Top routes</h3>
      {#if view.topRoutes.length === 0}
        <p class="muted">No calls in the window.</p>
      {:else}
        <table>
          <thead><tr><th>Route</th><th>Calls</th></tr></thead>
          <tbody>
            {#each view.topRoutes as row, i (i)}
              <tr>
                <td class="mono">{row.key || "(unattributed)"}</td>
                <td>{fmtCalls(row.calls)}</td>
              </tr>
            {/each}
          </tbody>
        </table>
      {/if}
    </div>

    <div class="card">
      <h3>Top repos</h3>
      {#if view.topRepos.length === 0}
        <p class="muted">No calls in the window.</p>
      {:else}
        <table>
          <thead><tr><th>Repo</th><th>Calls</th></tr></thead>
          <tbody>
            {#each view.topRepos as row, i (i)}
              <tr>
                <td class="mono">{row.key || "(unattributed)"}</td>
                <td>{fmtCalls(row.calls)}</td>
              </tr>
            {/each}
          </tbody>
        </table>
      {/if}
    </div>
  </div>
{/if}

<div class="card">
  <h3>Historical usage (VictoriaMetrics)</h3>
  <p class="muted">
    Ranked forge API callers over a configurable window, computed from the
    counter samples the daemon pushes over OTLP into VictoriaMetrics.
    Unlike the live panels above, this ranking survives daemon restarts and
    reaches back days (issue #645).
  </p>

  <div class="usage-controls">
    <label>
      Window
      <select bind:value={usageWindow}>
        <option value="1h">Last 1h</option>
        <option value="24h">Last 24h</option>
        <option value="7d">Last 7d</option>
        <option value="30d">Last 30d</option>
      </select>
    </label>
    <label>
      Group by
      <select bind:value={usageGroupBy}>
        <option value="op">Op (agentloop function)</option>
        <option value="route">Route (endpoint template)</option>
        <option value="repo">Repo</option>
        <option value="loop">Loop</option>
      </select>
    </label>
  </div>

  {#if usageUnavailable}
    <p class="muted">
      VictoriaMetrics read-back (<code>VICTORIAMETRICS_URL</code>) is not
      configured on this daemon (or OTLP metric
      export is not wired up, so nothing was written). See
      <a href="/docs/otel">Observability</a> for the pipeline.
    </p>
  {:else if usageError}
    <p class="error">{usageError}</p>
  {:else if usageLoading && !usageView}
    <p class="muted">Loading…</p>
  {:else if usageView}
    {#if usageView.rows.length === 0}
      <p class="muted">No calls recorded in the selected window.</p>
    {:else}
      <table>
        <thead>
          <tr>
            <th>{usageView.groupBy === "op" ? "Op" : usageView.groupBy === "route" ? "Route" : usageView.groupBy === "repo" ? "Repo" : "Loop"}</th>
            <th>Calls in last {usageView.window}</th>
          </tr>
        </thead>
        <tbody>
          {#each usageView.rows as row, i (i)}
            <tr>
              <td class="mono">{row.key || "(unattributed)"}</td>
              <td>{fmtCalls(row.calls)}</td>
            </tr>
          {/each}
        </tbody>
      </table>
    {/if}
  {/if}
</div>

<style>
  .totals {
    display: flex;
    gap: 2rem;
    flex-wrap: wrap;
    margin-bottom: 1rem;
  }
  .stat .label {
    font-size: 0.85em;
    color: var(--muted, #777);
  }
  .stat .value {
    font-size: 1.6em;
    font-weight: 600;
  }
  .warn-banner {
    background: #fdecea;
    color: #7a1e14;
    border: 1px solid #f0a19a;
    border-radius: 4px;
    padding: 0.6rem 1rem;
    margin-bottom: 1rem;
  }
  .columns {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(260px, 1fr));
    gap: 1rem;
  }
  .gauge {
    display: inline-block;
    width: 80px;
    height: 8px;
    background: var(--border, #e2e2e2);
    border-radius: 4px;
    overflow: hidden;
    vertical-align: middle;
    margin-right: 0.4em;
  }
  .fill {
    height: 100%;
    background: #4a8fe7;
  }
  .fill.mid {
    background: #f0a02f;
  }
  .fill.low {
    background: #d94a3a;
  }
  tr.warn {
    background: #fdecea;
  }
  td.mono {
    font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
    font-size: 0.9em;
  }
  .usage-controls {
    display: flex;
    gap: 1rem;
    align-items: center;
    flex-wrap: wrap;
    margin: 0.5rem 0 1rem;
  }
  .usage-controls label {
    display: inline-flex;
    align-items: center;
    gap: 0.4rem;
    font-size: 0.9em;
    color: var(--muted, #555);
  }
</style>
