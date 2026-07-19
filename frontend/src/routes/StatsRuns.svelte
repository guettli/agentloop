<script lang="ts">
  import { onMount } from "svelte";
  import { api, type RunCostStatsView } from "../lib/api/client";
  import { links, navigate } from "../lib/router";

  // The look-back chips let an operator toggle between "burn rate right now"
  // (24h), "last week", and the default month view without losing the page.
  // Values are UTC-day counts because the backend zero-fills the timeline
  // per UTC midnight — see RunCostStats in internal/webui/data.go. Issue #942.
  type Window = { label: string; days: number };
  const windows: Window[] = [
    { label: "24h", days: 1 },
    { label: "7d", days: 7 },
    { label: "30d", days: 30 },
  ];
  let windowDays = $state(30);

  let stats = $state<RunCostStatsView | null>(null);
  let error = $state<string | null>(null);
  let loading = $state(true);
  let hovered = $state<number | null>(null);

  async function load() {
    loading = true;
    try {
      stats = await api.getRunCostStats({ days: windowDays });
      error = null;
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    } finally {
      loading = false;
    }
  }

  function setWindow(days: number) {
    if (days === windowDays) return;
    windowDays = days;
    void load();
  }

  onMount(load);

  function fmtInt(n: number): string {
    return n.toLocaleString("en-US").replace(/,/g, " ");
  }

  // fmtUSD renders a dollar figure with two decimal places for pennies and
  // whole dollars for anything ≥ $10 so the table stays scannable.
  function fmtUSD(n: number): string {
    if (n >= 10) return "$" + n.toFixed(0);
    return "$" + n.toFixed(2);
  }

  function fmtDuration(sec: number): string {
    if (sec <= 0) return "—";
    if (sec < 60) return `${sec}s`;
    const m = Math.floor(sec / 60);
    if (m < 60) return `${m}m ${sec % 60}s`;
    const h = Math.floor(m / 60);
    return `${h}h ${m % 60}m`;
  }

  function fmtStart(iso: string): string {
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return "—";
    return d.toISOString().replace("T", " ").slice(0, 16) + " UTC";
  }

  let chart = $derived.by(() => {
    if (!stats) return null;
    const tl = stats.timeline;
    const max = Math.max(0.0001, ...tl.map((b) => b.costUSD));
    const width = 720;
    const height = 220;
    const padL = 48;
    const padR = 8;
    const padT = 10;
    const padB = 28;
    const innerW = width - padL - padR;
    const innerH = height - padT - padB;
    const slot = innerW / Math.max(tl.length, 1);
    const barW = Math.max(2, slot * 0.7);
    const bars = tl.map((b, i) => {
      const x = padL + i * slot + (slot - barW) / 2;
      const h = (b.costUSD / max) * innerH;
      return {
        i,
        x,
        barW,
        h,
        y: padT + innerH - h,
        date: b.date,
        cost: b.costUSD,
        runs: b.runs,
        input: b.inputTokens,
        output: b.outputTokens,
      };
    });
    const tickStep = Math.max(1, Math.round(tl.length / 6));
    const ticks = bars
      .filter((_, i) => i === 0 || i === bars.length - 1 || i % tickStep === 0)
      .map((b) => ({ x: b.x + b.barW / 2, label: b.date.slice(5) }));
    const yTicks = [
      { y: padT + innerH, label: "$0" },
      { y: padT + innerH / 2, label: fmtUSD(max / 2) },
      { y: padT, label: fmtUSD(max) },
    ];
    return { width, height, padL, padR, padT, padB, bars, ticks, yTicks };
  });
</script>

<div class="crumbs"><a href={links.dashboard()}>Dashboard</a> / run cost</div>
<h2>Per-run cost / tokens / duration</h2>
<p class="muted">
  Cross-repo leaderboard sourced from every run's <code>run-stats.json</code>.
  Dollar figures prefer the recorded per-run cost; older runs fall back to a
  flat per-million estimate.
</p>

<div class="chips" role="tablist" aria-label="look-back window">
  {#each windows as w (w.days)}
    <button
      class="chip"
      class:active={windowDays === w.days}
      onclick={() => setWindow(w.days)}
      role="tab"
      aria-selected={windowDays === w.days}
    >
      {w.label}
    </button>
  {/each}
</div>

{#if error}<p class="error">{error}</p>{/if}
{#if loading && !stats}<p class="muted">Loading…</p>{/if}

{#if stats}
  <div class="card totals">
    <div class="stat">
      <div class="label">Cost</div>
      <div class="value">{fmtUSD(stats.totalCostUSD)}</div>
    </div>
    <div class="stat">
      <div class="label">Runs ({stats.daysWindow}d)</div>
      <div class="value">{fmtInt(stats.totalRuns)}</div>
    </div>
    <div class="stat" title="Cost of runs whose run-stats.json recorded success: false — money burned on retries and rate-limit failures.">
      <div class="label">Burned on failures</div>
      <div class="value burned">
        {fmtUSD(stats.failedCostUSD)}
        <span class="sub">/ {fmtInt(stats.failedRuns)} runs</span>
      </div>
    </div>
    <div class="stat">
      <div class="label">Input tokens</div>
      <div class="value">{fmtInt(stats.totalInput)}</div>
    </div>
    <div class="stat">
      <div class="label">Output tokens</div>
      <div class="value">{fmtInt(stats.totalOutput)}</div>
    </div>
    <div class="stat">
      <div class="label">Wall-clock</div>
      <div class="value">{fmtDuration(stats.totalDurationSeconds)}</div>
    </div>
  </div>

  <div class="card">
    <h3>Estimated cost per day</h3>
    {#if chart}
      <svg viewBox="0 0 {chart.width} {chart.height}" role="img" aria-label="estimated cost per day">
        {#each chart.yTicks as t (t.label)}
          <line x1={chart.padL} x2={chart.width - chart.padR} y1={t.y} y2={t.y} class="grid" />
          <text x={chart.padL - 4} y={t.y + 4} text-anchor="end" class="axis">{t.label}</text>
        {/each}
        {#each chart.bars as b (b.i)}
          <g
            role="presentation"
            onmouseenter={() => (hovered = b.i)}
            onmouseleave={() => (hovered = null)}
          >
            {#if b.h > 0}
              <rect x={b.x} y={b.y} width={b.barW} height={b.h} class="bar" />
            {/if}
            <rect
              x={b.x}
              y={chart.padT}
              width={b.barW}
              height={chart.height - chart.padT - chart.padB}
              class="hit"
            />
          </g>
        {/each}
        {#each chart.ticks as t (t.x)}
          <text x={t.x} y={chart.height - 8} text-anchor="middle" class="axis">{t.label}</text>
        {/each}
      </svg>
      <div class="row legend">
        {#if hovered != null}
          {@const b = chart.bars[hovered]}
          <span class="muted hover">
            {b.date} — {fmtUSD(b.cost)} · {b.runs} runs · in {fmtInt(b.input)} · out {fmtInt(b.output)}
          </span>
        {/if}
      </div>
    {/if}
  </div>

  <div class="grid two">
    <div class="card">
      <h3>By repo</h3>
      {#if stats.byLoop.length === 0}
        <p class="muted">No runs recorded in the last {stats.daysWindow} days.</p>
      {:else}
        <table>
          <thead>
            <tr><th>Repo</th><th>Runs</th><th>Cost</th><th>Tokens</th></tr>
          </thead>
          <tbody>
            {#each stats.byLoop as g (g.key)}
              <tr class="clickable" onclick={() => navigate(links.loop(g.key))}>
                <td>{g.key}</td>
                <td>{g.runs}</td>
                <td><b>{fmtUSD(g.costUSD)}</b></td>
                <td>{fmtInt(g.inputTokens + g.outputTokens)}</td>
              </tr>
            {/each}
          </tbody>
        </table>
      {/if}
    </div>

    <div class="card">
      <h3>By phase</h3>
      {#if stats.byPhase.length === 0}
        <p class="muted">No runs recorded in the last {stats.daysWindow} days.</p>
      {:else}
        <table>
          <thead>
            <tr><th>Phase</th><th>Runs</th><th>Cost</th><th>Tokens</th></tr>
          </thead>
          <tbody>
            {#each stats.byPhase as g (g.key || "(none)")}
              <tr>
                <td>{g.key || "(none)"}</td>
                <td>{g.runs}</td>
                <td><b>{fmtUSD(g.costUSD)}</b></td>
                <td>{fmtInt(g.inputTokens + g.outputTokens)}</td>
              </tr>
            {/each}
          </tbody>
        </table>
      {/if}
    </div>
  </div>

  <div class="card">
    <h3>Top spender issues</h3>
    {#if stats.byIssue.length === 0}
      <p class="muted">No runs recorded in the last {stats.daysWindow} days.</p>
    {:else}
      <table>
        <thead>
          <tr>
            <th>Repo</th>
            <th>Issue</th>
            <th>Runs</th>
            <th>Cost</th>
            <th>Tokens</th>
          </tr>
        </thead>
        <tbody>
          {#each stats.byIssue as g (g.loopName + "#" + g.issueNumber)}
            <tr class="clickable" onclick={() => navigate(links.issue(g.loopName, g.issueNumber))}>
              <td>{g.loopName}</td>
              <td>#{g.issueNumber} {g.issueTitle || ""}</td>
              <td>{g.runs}</td>
              <td><b>{fmtUSD(g.costUSD)}</b></td>
              <td>{fmtInt(g.inputTokens + g.outputTokens)}</td>
            </tr>
          {/each}
        </tbody>
      </table>
    {/if}
  </div>

  <div class="card">
    <h3>Most expensive runs</h3>
    {#if stats.topRuns.length === 0}
      <p class="muted">No runs recorded in the last {stats.daysWindow} days.</p>
    {:else}
      <table>
        <thead>
          <tr>
            <th>Started</th>
            <th>Repo</th>
            <th>Issue</th>
            <th>Phase</th>
            <th>Duration</th>
            <th>Input</th>
            <th>Output</th>
            <th>Cost</th>
          </tr>
        </thead>
        <tbody>
          {#each stats.topRuns as r (r.loopName + "/" + r.issueNumber + "/" + r.runName)}
            <tr class="clickable" onclick={() => navigate(links.run(r.loopName, r.issueNumber, r.runName))}>
              <td>{fmtStart(r.startTime)}</td>
              <td>{r.loopName}</td>
              <td>#{r.issueNumber} {r.issueTitle || ""}</td>
              <td>{r.phase || "(none)"}</td>
              <td>{fmtDuration(r.durationSeconds)}</td>
              <td>{fmtInt(r.inputTokens)}</td>
              <td>{fmtInt(r.outputTokens)}</td>
              <td><b>{fmtUSD(r.costUSD)}</b></td>
            </tr>
          {/each}
        </tbody>
      </table>
    {/if}
  </div>
{/if}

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
  svg {
    width: 100%;
    height: auto;
    display: block;
  }
  .bar {
    fill: var(--accent, #4a8fe7);
  }
  .bar:hover {
    opacity: 0.85;
  }
  .hit {
    fill: transparent;
    pointer-events: all;
  }
  .grid.two {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(320px, 1fr));
    gap: 1rem;
  }
  .grid.two > .card {
    margin: 0;
  }
  .legend {
    margin-top: 0.5rem;
    gap: 0.5rem;
    align-items: center;
    flex-wrap: wrap;
    min-height: 1.2em;
  }
  .hover {
    margin-left: auto;
  }
  .chips {
    display: flex;
    gap: 0.35rem;
    margin: 0 0 0.75rem 0;
  }
  .chip {
    border: 1px solid var(--border, #ccc);
    background: transparent;
    color: inherit;
    padding: 0.15rem 0.7rem;
    border-radius: 999px;
    cursor: pointer;
    font-size: 0.9em;
  }
  .chip.active {
    background: var(--accent, #4a8fe7);
    border-color: var(--accent, #4a8fe7);
    color: #fff;
  }
  .value.burned {
    color: var(--danger, #c0392b);
  }
  .value .sub {
    font-size: 0.55em;
    font-weight: 400;
    color: var(--muted, #777);
    margin-left: 0.3rem;
  }
</style>
