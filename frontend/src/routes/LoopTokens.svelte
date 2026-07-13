<script lang="ts">
  import { onMount } from "svelte";
  import { api, type TokenStatsView } from "../lib/api/client";
  import { links, navigate } from "../lib/router";

  let { loop }: { loop: string } = $props();

  let stats = $state<TokenStatsView | null>(null);
  let error = $state<string | null>(null);
  let loading = $state(true);
  let hovered = $state<number | null>(null);

  async function load() {
    loading = true;
    try {
      stats = await api.getLoopTokens(loop);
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

  onMount(load);

  // Group-thousand formatting so 1234567 reads as "1 234 567" instead of an
  // unreadable wall of digits.
  function fmt(n: number): string {
    return n.toLocaleString("en-US").replace(/,/g, " ");
  }

  // chartBars derives the SVG bar geometry from the timeline. Each bar shows
  // input (bottom) + output (top) stacked. The Y axis is scaled to the heaviest
  // single-day total so quiet days do not flatten to invisible slivers.
  let chart = $derived.by(() => {
    if (!stats) return null;
    const tl = stats.timeline;
    const max = Math.max(1, ...tl.map((b) => b.inputTokens + b.outputTokens));
    const width = 720;
    const height = 220;
    const padL = 40;
    const padR = 8;
    const padT = 10;
    const padB = 28;
    const innerW = width - padL - padR;
    const innerH = height - padT - padB;
    const slot = innerW / Math.max(tl.length, 1);
    const barW = Math.max(2, slot * 0.7);
    const bars = tl.map((b, i) => {
      const total = b.inputTokens + b.outputTokens;
      const x = padL + i * slot + (slot - barW) / 2;
      const totalH = (total / max) * innerH;
      const inputH = (b.inputTokens / max) * innerH;
      const outputH = totalH - inputH;
      return {
        i,
        x,
        barW,
        inputH,
        outputH,
        inputY: padT + innerH - inputH,
        outputY: padT + innerH - totalH,
        date: b.date,
        input: b.inputTokens,
        output: b.outputTokens,
        total,
      };
    });
    // Tick labels every ~7 bars so they don't pile up; first and last always
    // labelled so the axis range is unambiguous.
    const tickStep = Math.max(1, Math.round(tl.length / 6));
    const ticks = bars
      .filter((_, i) => i === 0 || i === bars.length - 1 || i % tickStep === 0)
      .map((b) => ({ x: b.x + b.barW / 2, label: b.date.slice(5) }));
    // Y-axis: zero plus a single mid-line so the chart has scale without
    // becoming chart-junk.
    const yTicks = [
      { y: padT + innerH, label: "0" },
      { y: padT + innerH / 2, label: fmt(Math.round(max / 2)) },
      { y: padT, label: fmt(max) },
    ];
    return { width, height, padL, padR, padT, padB, bars, ticks, yTicks };
  });
</script>

<div class="crumbs"><a href={links.dashboard()}>Dashboard</a> / <a href={links.loop(loop)}>{loop}</a> / tokens</div>
<h2>{loop} — token spend</h2>

{#if error}<p class="error">{error}</p>{/if}
{#if loading && !stats}<p class="muted">Loading…</p>{/if}

{#if stats}
  <div class="card totals">
    <div class="stat">
      <div class="label">Total tokens</div>
      <div class="value">{fmt(stats.totalInput + stats.totalOutput)}</div>
    </div>
    <div class="stat">
      <div class="label">Input</div>
      <div class="value">{fmt(stats.totalInput)}</div>
    </div>
    <div class="stat">
      <div class="label">Output</div>
      <div class="value">{fmt(stats.totalOutput)}</div>
    </div>
    {#if stats.totalCachedRead}
      <div class="stat">
        <div class="label">Cache read</div>
        <div class="value">{fmt(stats.totalCachedRead)}</div>
      </div>
    {/if}
    {#if stats.totalCachedWrite}
      <div class="stat">
        <div class="label">Cache write</div>
        <div class="value">{fmt(stats.totalCachedWrite)}</div>
      </div>
    {/if}
    <div class="stat">
      <div class="label">Runs ({stats.daysWindow}d)</div>
      <div class="value">{fmt(stats.totalRuns)}</div>
    </div>
  </div>

  <div class="card">
    <h3>Tokens per day</h3>
    {#if chart}
      <svg viewBox="0 0 {chart.width} {chart.height}" role="img" aria-label="token spend per day">
        {#each chart.yTicks as t (t.label)}
          <line
            x1={chart.padL}
            x2={chart.width - chart.padR}
            y1={t.y}
            y2={t.y}
            class="grid"
          />
          <text x={chart.padL - 4} y={t.y + 4} text-anchor="end" class="axis">{t.label}</text>
        {/each}
        {#each chart.bars as b (b.i)}
          <g
            role="presentation"
            onmouseenter={() => (hovered = b.i)}
            onmouseleave={() => (hovered = null)}
          >
            {#if b.outputH > 0}
              <rect x={b.x} y={b.outputY} width={b.barW} height={b.outputH} class="bar output" />
            {/if}
            {#if b.inputH > 0}
              <rect x={b.x} y={b.inputY} width={b.barW} height={b.inputH} class="bar input" />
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
        <span class="swatch input"></span><span>input</span>
        <span class="swatch output"></span><span>output</span>
        {#if hovered != null}
          {@const b = chart.bars[hovered]}
          <span class="muted hover">{b.date} — in {fmt(b.input)} · out {fmt(b.output)}</span>
        {/if}
      </div>
    {/if}
  </div>

  <div class="card">
    <h3>Heaviest issues</h3>
    {#if stats.topIssues.length === 0}
      <p class="muted">No token usage recorded in the last {stats.daysWindow} days.</p>
    {:else}
      <table>
        <thead>
          <tr><th>#</th><th>Issue</th><th>Runs</th><th>Input</th><th>Output</th><th>Cache read</th><th>Total</th></tr>
        </thead>
        <tbody>
          {#each stats.topIssues as row (row.number)}
            <tr class="clickable" onclick={() => navigate(links.issue(loop, row.number))}>
              <td>{row.number}</td>
              <td>{row.title || `#${row.number}`}</td>
              <td>{row.runCount}</td>
              <td>{fmt(row.inputTokens)}</td>
              <td>{fmt(row.outputTokens)}</td>
              <td>{fmt(row.cachedReadTokens)}</td>
              <td><b>{fmt(row.inputTokens + row.outputTokens)}</b></td>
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
  .bar.input {
    fill: var(--accent, #4a8fe7);
  }
  .bar.output {
    fill: var(--accent-2, #f0a02f);
  }
  .bar:hover {
    opacity: 0.85;
  }
  .hit {
    fill: transparent;
    pointer-events: all;
  }
  .grid {
    stroke: var(--border, #e2e2e2);
    stroke-width: 1;
  }
  .axis {
    font-size: 10px;
    fill: var(--muted, #777);
  }
  .legend {
    margin-top: 0.5rem;
    gap: 0.5rem;
    align-items: center;
    flex-wrap: wrap;
  }
  .swatch {
    display: inline-block;
    width: 12px;
    height: 12px;
    border-radius: 2px;
  }
  .swatch.input {
    background: var(--accent, #4a8fe7);
  }
  .swatch.output {
    background: var(--accent-2, #f0a02f);
  }
  .hover {
    margin-left: auto;
  }
</style>
