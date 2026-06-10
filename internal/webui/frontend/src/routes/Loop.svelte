<script lang="ts">
  import { onMount } from "svelte";
  import Layout from "../lib/Layout.svelte";
  import SummaryStrip from "../lib/SummaryStrip.svelte";
  import RelativeTime from "../lib/RelativeTime.svelte";
  import { api, ApiError } from "../lib/api";
  import type { DashboardView, IssueView } from "../lib/api";
  import { subscribe } from "../lib/sse";
  import { setFlash } from "../lib/stores";

  // Loop view: live-updating issue table. Replaces the old
  // `hx-get … every 15s` poll on /loop/{name}; SSE issue events patch
  // single rows in place so the rest of the table does not flicker.
  let { params = {} }: { params?: Record<string, string> } = $props();
  const loopName = $derived(params.loop ?? "");

  let issues = $state<IssueView[]>([]);
  let summary = $state<DashboardView["total"] | null>(null);
  let loopRepoURL = $state<string>("");
  let loading = $state(true);
  let pulsing = $state<Record<number, boolean>>({});

  async function reload() {
    try {
      const [list, dash, loops] = await Promise.all([
        api.loopIssues(loopName),
        api.dashboard(),
        api.loops(),
      ]);
      issues = list;
      summary = dash.perLoop[loopName] ?? dash.total;
      const me = loops.find((l) => l.name === loopName);
      loopRepoURL = me?.repoURL ?? "";
    } catch (e) {
      if (!(e instanceof ApiError) || e.status !== 401) {
        setFlash(
          "danger",
          `Failed to load loop ${loopName}: ${
            e instanceof Error ? e.message : String(e)
          }`,
        );
      }
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    void reload();
    // Live issue events: when an issue this page is showing changes,
    // patch the row and pulse it briefly so the user sees the update.
    const offIssue = subscribe("issue", (iv) => {
      const idx = issues.findIndex((x) => x.number === iv.number);
      if (idx >= 0) {
        issues[idx] = iv;
        pulsing[iv.number] = true;
        setTimeout(() => {
          pulsing[iv.number] = false;
          pulsing = { ...pulsing };
        }, 1500);
        pulsing = { ...pulsing };
      } else {
        // A brand-new issue showed up: re-fetch so it lands sorted.
        void reload();
      }
    });
    const offDash = subscribe("dashboard", (d) => {
      summary = d.perLoop[loopName] ?? d.total;
    });
    return () => {
      offIssue();
      offDash();
    };
  });
</script>

<Layout title={loopName}>
  <nav aria-label="breadcrumb">
    <ol class="breadcrumb">
      <li class="breadcrumb-item"><a href="#/">Dashboard</a></li>
      <li class="breadcrumb-item active">{loopName}</li>
    </ol>
  </nav>

  <h1 class="mb-3">{loopName}</h1>
  {#if loopRepoURL}
    <p class="text-muted"><code>{loopRepoURL}</code></p>
  {/if}

  <h2 class="h4">Issues</h2>

  {#if loading}
    <p class="text-muted">Loading…</p>
  {/if}

  {#if summary && issues.length > 0}
    <div
      class="card mb-3 summary-strip summary-strip-{summary.health}"
      aria-label="Issue summary for this loop"
    >
      <div class="card-body py-2">
        <div class="d-flex flex-wrap align-items-center gap-3">
          <SummaryStrip {summary} />
        </div>
      </div>
    </div>
  {/if}

  {#if issues.length === 0 && !loading}
    <div class="alert alert-info" role="status">
      <p class="mb-1">
        <strong>No per-issue runtime data yet.</strong> The loop is configured,
        but agentloop has not yet observed an issue carrying one of its prompt
        labels.
      </p>
      <p class="mb-0 small">
        Open or label an issue with a prompt's <code>InputLabel</code> (e.g.
        <code>loop/plan</code>), then wait for the next cron tick.
      </p>
    </div>
  {:else}
    <div class="table-responsive">
      <table class="table table-sm table-hover align-middle">
        <thead>
          <tr>
            <th>#</th>
            <th>Prompt</th>
            <th>Lock</th>
            <th>Latest run</th>
            <th>Result</th>
            <th>Rate limit</th>
            <th>Links</th>
          </tr>
        </thead>
        <tbody>
          {#each issues as iv (iv.number)}
            <tr class:live-pulse={pulsing[iv.number]}>
              <td>
                <a href="#/loops/{loopName}/issues/{iv.number}"
                  >#{iv.number}</a
                >
                {#if iv.issueURL}
                  <a
                    href={iv.issueURL}
                    target="_blank"
                    rel="noopener noreferrer"
                    title="Open issue #{iv.number} on the forge">↗</a
                  >
                {/if}
              </td>
              <td>{iv.prompt || "—"}</td>
              <td>
                {#if iv.hasLock}
                  <span class={iv.lockLive ? "lock-live" : "lock-stale"}>
                    {iv.lockLive ? "live" : "stale"} PID {iv.lockPID}
                  </span>
                {:else}
                  <span class="text-muted">—</span>
                {/if}
              </td>
              <td>
                {#if iv.hasLatestRun}
                  <div><RelativeTime value={iv.latestRunStart} /></div>
                  <small class="text-muted">{iv.latestRun}</small>
                {:else}
                  <span class="text-muted">—</span>
                {/if}
              </td>
              <td>
                {#if iv.result}
                  {#if iv.result.success}
                    <span class="run-success">success</span>
                    {#if iv.result.stopReason}
                      <small class="text-muted">({iv.result.stopReason})</small>
                    {/if}
                  {:else}
                    <span class="run-failure">incomplete</span>
                    {#if iv.result.errorMessage}
                      <small class="text-muted">{iv.result.errorMessage}</small>
                    {/if}
                  {/if}
                {:else}
                  <span class="text-muted">—</span>
                {/if}
              </td>
              <td>{iv.rateLimitCount}/{iv.rateLimitMax}</td>
              <td>
                {#if iv.planPRURL}
                  <a href={iv.planPRURL} target="_blank" rel="noopener noreferrer"
                    >plan PR #{iv.planPRNumber} ↗</a
                  >
                {/if}
                {#if iv.planPRURL && iv.codePRURL}<br />{/if}
                {#if iv.codePRURL}
                  <a href={iv.codePRURL} target="_blank" rel="noopener noreferrer"
                    >PR #{iv.codePRNumber} ↗</a
                  >
                {/if}
                {#if !iv.planPRURL && !iv.codePRURL}
                  <span class="text-muted">—</span>
                {/if}
              </td>
            </tr>
          {/each}
        </tbody>
      </table>
    </div>
  {/if}
</Layout>
