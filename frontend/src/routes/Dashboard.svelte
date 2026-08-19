<script lang="ts">
  import { onMount } from "svelte";
  import { api, type LoopView, type RecentIssueRow } from "../lib/api/client";
  import { links, navigate } from "../lib/router";
  import { statusOf } from "../lib/issueStatus";
  import { dashboardState, initDashboardStream } from "../lib/state.svelte";
  import WaitingForYou from "../lib/WaitingForYou.svelte";
  import WaitBadge from "../lib/WaitBadge.svelte";

  // How many "last issues" rows are shown before the "…" affordance appears
  // (issue #755). Older rows past this cap ride in the same payload but stay
  // hidden until the user expands the strip.
  const RECENT_COLLAPSED = 7;

  // The DashboardView comes from the shared store so the "Waiting for you"
  // view, the breadcrumb badge and the repo pages all read one live snapshot
  // kept fresh over the `dashboard` SSE event (issue #1037). The loops list
  // rarely changes, so it keeps its own one-off fetch.
  const dashboard = $derived(dashboardState.view);
  let loops = $state<LoopView[]>([]);
  let loopsError = $state<string | null>(null);
  let loading = $state(true);
  let recentExpanded = $state(false);
  const error = $derived(loopsError ?? dashboardState.error);
  const waitingTotal = $derived(dashboard?.waitingForYou.total ?? 0);

  async function loadLoops() {
    try {
      loops = await api.listLoops();
      loopsError = null;
    } catch (e) {
      loopsError = e instanceof Error ? e.message : String(e);
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    initDashboardStream();
    loadLoops();
  });

  function badgeClass(health: string): string {
    return health === "red" ? "red" : health === "amber" ? "amber" : "green";
  }

  // prBadgeClass maps a PR's lifecycle state to a shared .badge.<colour>
  // class so open/merged/closed PRs are visually distinct at a glance. See
  // issue #926; matches the helper in LoopIssues.svelte.
  function prBadgeClass(state: string): string {
    switch (state) {
      case "open":
        return "green";
      case "merged":
        return "purple";
      case "closed":
        return "red";
      default:
        return "grey";
    }
  }

  // Clicking the health badge should take the user to the per-loop details
  // page instead of following the surrounding card link, which lands on the
  // full issues list. preventDefault stops the browser from navigating to the
  // outer <a>'s href (see App.svelte's window-level interceptor which also
  // early-returns when defaultPrevented is set).
  function openLoopHealth(e: Event, loop: string) {
    e.preventDefault();
    navigate(links.loopHealth(loop));
  }

  const recentIssues = $derived<RecentIssueRow[]>(dashboard?.recentIssues ?? []);
  const recentVisible = $derived(
    recentExpanded ? recentIssues : recentIssues.slice(0, RECENT_COLLAPSED),
  );
  const recentHiddenCount = $derived(
    Math.max(0, recentIssues.length - RECENT_COLLAPSED),
  );
</script>

<h2>
  Dashboard<WaitBadge count={waitingTotal} title={`${waitingTotal} waiting for you across all repos`} />
</h2>
{#if error}
  <p class="error">{error}</p>
{/if}

<WaitingForYou view={dashboard?.waitingForYou} />

{#if recentIssues.length > 0}
  <div class="card" style="margin-bottom:1rem">
    <h3 style="margin-top:0">Last issues</h3>
    <table class="recent">
      <thead>
        <tr>
          <th>Repo</th>
          <th>#</th>
          <th>Issue</th>
          <th>PR</th>
          <th>Status</th>
          <th>Latest run</th>
        </tr>
      </thead>
      <tbody>
        {#each recentVisible as r (r.loop + "#" + r.number)}
          {@const st = statusOf(r)}
          <tr
            class="clickable"
            onclick={() => navigate(links.issue(r.loop, r.number))}
          >
            <td>
              <a
                class="badge accent"
                href={links.loop(r.loop)}
                onclick={(e) => e.stopPropagation()}
              >{r.loop}</a>
            </td>
            <td>{r.number}</td>
            <td>
              <a
                class="title"
                href={links.issue(r.loop, r.number)}
                onclick={(e) => e.stopPropagation()}
              >{r.title || r.prompt || `Issue #${r.number}`}</a>
            </td>
            <td class="pr-cell">
              {#if r.planPRNumber}
                <a
                  href={r.planPRURL}
                  class="badge {prBadgeClass(r.planPRState)} pr-badge"
                  target="_blank"
                  rel="noopener"
                  onclick={(e) => e.stopPropagation()}
                  title={r.planPRState ? `plan PR #${r.planPRNumber} — ${r.planPRState}` : `plan PR #${r.planPRNumber} — state not yet mirrored`}
                >plan #{r.planPRNumber}{#if r.planPRState} · {r.planPRState}{/if}</a>
              {/if}
              {#if r.codePRNumber}
                <a
                  href={r.codePRURL}
                  class="badge {prBadgeClass(r.codePRState)} pr-badge"
                  target="_blank"
                  rel="noopener"
                  onclick={(e) => e.stopPropagation()}
                  title={r.codePRState ? `code PR #${r.codePRNumber} — ${r.codePRState}` : `code PR #${r.codePRNumber} — state not yet mirrored`}
                >code #{r.codePRNumber}{#if r.codePRState} · {r.codePRState}{/if}</a>
              {/if}
              {#if !r.planPRNumber && !r.codePRNumber}<span class="muted">—</span>{/if}
            </td>
            <td>
              <span class="badge {st.cls}" title={st.detail || ""}>{st.label}</span>
            </td>
            <td class="muted">{new Date(r.latestRunStart).toLocaleString()}</td>
          </tr>
        {/each}
      </tbody>
    </table>
    {#if recentHiddenCount > 0}
      <div class="row" style="justify-content:center;margin-top:0.5rem">
        <button
          type="button"
          class="expand"
          onclick={() => (recentExpanded = !recentExpanded)}
          aria-expanded={recentExpanded}
        >
          {recentExpanded ? "Show fewer" : `… show more (${recentHiddenCount})`}
        </button>
      </div>
    {/if}
  </div>
{/if}

{#if dashboard}
  <div class="card" style="margin-bottom:1rem">
    <h3>All repos</h3>
    <div class="row" style="gap:1rem;flex-wrap:wrap">
      <span class="badge {badgeClass(dashboard.total.health)}">{dashboard.total.health}</span>
      <span>total <b>{dashboard.total.total}</b></span>
      <span>running <b>{dashboard.total.running}</b></span>
      <span>awaiting CI <b>{dashboard.total.awaitingCI}</b></span>
      <span>failed 24h <b>{dashboard.total.failed24h}</b></span>
      <span>done <b>{dashboard.total.done}</b></span>
      <span style="margin-left:auto">
        <a href={links.forgeAPI()}>Forge API budget →</a>
        <span class="muted" style="margin:0 0.5em">·</span>
        <a href={links.statsRuns()}>Run cost →</a>
      </span>
    </div>
  </div>
{/if}

<div class="grid">
  {#each loops as loop (loop.name)}
    {@const s = dashboard?.perLoop[loop.name]}
    <a class="card" href={links.loop(loop.name)} style="display:block">
      <h3>{loop.name}</h3>
      <div class="muted" style="word-break:break-all">{loop.repoURL}</div>
      {#if s}
        <div class="row" style="margin-top:0.5rem;gap:0.75rem;flex-wrap:wrap">
          <span
            class="badge health-badge {badgeClass(s.health)}"
            role="link"
            tabindex="0"
            title="Show what makes this repo {s.health}"
            onclick={(e) => openLoopHealth(e, loop.name)}
            onkeydown={(e) => {
              if (e.key === "Enter" || e.key === " ") openLoopHealth(e, loop.name);
            }}
          >{s.health}</span>
          <span class="muted">{s.total} issues</span>
          {#if s.running}<span class="badge accent">{s.running} running</span>{/if}
          {#if s.failed24h}<span class="badge red">{s.failed24h} failed</span>{/if}
        </div>
      {/if}
      {#if !loop.webhookConfigured}
        <div
          class="no-webhook-warning"
          title={loop.webhookReason
            ? `Webhook not wired: ${loop.webhookReason}. This loop only reacts on the --interval safety-net tick.`
            : "This loop only reacts on the --interval safety-net tick."}
        >
          ⚠ No webhook — tick-only
          {#if loop.webhookReason}
            <span class="reason">({loop.webhookReason})</span>
          {/if}
        </div>
      {/if}
    </a>
  {/each}
</div>
{#if loading && loops.length === 0}
  <p class="muted">Loading…</p>
{:else if loops.length === 0 && !error}
  <p class="muted">No repos configured.</p>
{/if}

<style>
  .health-badge {
    cursor: pointer;
  }
  .health-badge:hover,
  .health-badge:focus {
    outline: 2px solid currentColor;
    outline-offset: 1px;
  }
  .no-webhook-warning {
    margin-top: 0.5rem;
    padding: 0.25rem 0.5rem;
    background: #fff7e0;
    color: #5a3d00;
    border: 1px solid #e3c870;
    border-radius: 4px;
    font-size: 0.8rem;
    display: inline-block;
  }
  .no-webhook-warning .reason {
    opacity: 0.75;
    font-style: italic;
  }
  .recent {
    width: 100%;
    border-collapse: collapse;
  }
  .recent th,
  .recent td {
    text-align: left;
    padding: 0.35rem 0.5rem;
    border-bottom: 1px solid var(--border, #e1e1e3);
    vertical-align: middle;
  }
  .recent tr.clickable {
    cursor: pointer;
  }
  .recent tr.clickable:hover {
    background: var(--panel, #f6f6f7);
  }
  .recent .title {
    color: inherit;
    text-decoration: none;
    font-weight: 600;
  }
  .recent .title:hover {
    text-decoration: underline;
  }
  .expand {
    background: none;
    border: none;
    color: #1f6feb;
    cursor: pointer;
    font: inherit;
    padding: 0.25rem 0.5rem;
  }
  .expand:hover {
    text-decoration: underline;
  }
  .pr-cell {
    display: flex;
    flex-wrap: wrap;
    gap: 0.3rem;
    align-items: center;
    white-space: nowrap;
  }
  .pr-badge {
    text-decoration: none;
  }
  .pr-badge:hover {
    text-decoration: underline;
  }
</style>
