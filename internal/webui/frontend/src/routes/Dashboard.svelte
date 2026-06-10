<script lang="ts">
  import { onMount } from "svelte";
  import Layout from "../lib/Layout.svelte";
  import SummaryStrip from "../lib/SummaryStrip.svelte";
  import LoopBadge from "../lib/LoopBadge.svelte";
  import { api, ApiError } from "../lib/api";
  import type { DashboardView, GlobalLockView, LoopView } from "../lib/api";
  import { subscribe } from "../lib/sse";
  import { setFlash } from "../lib/stores";

  // Dashboard: per-loop summary strip + global lock card + loop list.
  // Mirrors the old dashboard.html template; the 15s htmx poll is
  // replaced by live updates from /api/v1/events (closes #138 for this
  // page).
  let dashboard = $state<DashboardView | null>(null);
  let loops = $state<LoopView[]>([]);
  let lock = $state<GlobalLockView | null>(null);
  let loading = $state(true);
  let error = $state<string | null>(null);

  onMount(() => {
    (async () => {
      try {
        const [d, ls, l] = await Promise.all([
          api.dashboard(),
          api.loops(),
          api.lock(),
        ]);
        dashboard = d;
        loops = ls;
        lock = l;
      } catch (e) {
        if (!(e instanceof ApiError) || e.status !== 401) {
          error = e instanceof Error ? e.message : String(e);
          setFlash("danger", `Failed to load dashboard: ${error}`);
        }
      } finally {
        loading = false;
      }
    })();
    const offDash = subscribe("dashboard", (d) => (dashboard = d));
    const offLock = subscribe("lock", (l) => (lock = l));
    return () => {
      offDash();
      offLock();
    };
  });
</script>

<Layout title="Dashboard">
  <h1 class="mb-4">Dashboard</h1>

  {#if loading}
    <p class="text-muted">Loading…</p>
  {/if}

  {#if dashboard && loops.length > 0}
    <div
      class="card mb-4 summary-strip summary-strip-{dashboard.total.health}"
      aria-label="Issue summary across all loops"
    >
      <div class="card-body py-2">
        <div class="d-flex flex-wrap align-items-center gap-3">
          <strong class="me-2">All loops</strong>
          <SummaryStrip summary={dashboard.total} />
        </div>
      </div>
    </div>
  {/if}

  <div class="card mb-4">
    <div class="card-header">Global lock</div>
    <div class="card-body">
      {#if lock?.held}
        <span class={lock.live ? "lock-live" : "lock-stale"}>
          {lock.live ? "live" : "stale"} (PID {lock.pid}, match {lock.match})
        </span>
      {:else if lock}
        <span class="text-muted">free</span>
      {:else}
        <span class="text-muted">—</span>
      {/if}
    </div>
  </div>

  <h2 class="h4">Loops</h2>
  {#if loops.length === 0 && !loading}
    <div class="alert alert-info" role="status">
      <p class="mb-1">
        <strong>No loops yet.</strong> Scaffold one with
        <code>agentloop init &lt;repo-url&gt;</code>, then point cron at the
        binary so it ticks.
      </p>
      <p class="mb-0 small">
        See <a
          href="https://github.com/guettli/agentloop#running"
          target="_blank"
          rel="noopener">README → Running</a> for the walkthrough.
      </p>
    </div>
  {:else if dashboard}
    <div class="list-group">
      {#each loops as l (l.name)}
        {@const s = dashboard.perLoop[l.name]}
        {#if s}
          <a
            href="#/loops/{l.name}"
            class="list-group-item list-group-item-action summary-strip-{s.health}"
          >
            <div
              class="d-flex w-100 justify-content-between align-items-center"
            >
              <h5 class="mb-1 d-flex align-items-center gap-2">
                <LoopBadge badge={s.badge} />
                {l.name}
              </h5>
              <small class="text-muted">{l.prompts.length} prompt(s)</small>
            </div>
            <p class="mb-1"><code>{l.repoURL}</code></p>
            <div
              class="d-flex flex-wrap align-items-center gap-3 mb-1"
            >
              <SummaryStrip summary={s} />
            </div>
            <small class="text-muted">Prompts: {l.prompts.join(", ")}</small>
          </a>
        {/if}
      {/each}
    </div>
  {/if}
</Layout>
