<script lang="ts">
  import { onMount } from "svelte";
  import Layout from "../lib/Layout.svelte";
  import RelativeTime from "../lib/RelativeTime.svelte";
  import { api, ApiError } from "../lib/api";
  import type { IssueDetail, IssueView, RunView } from "../lib/api";
  import { subscribe } from "../lib/sse";
  import { setFlash } from "../lib/stores";

  // Issue detail. This is the page that closes #138: SSE pushes both
  // issue-level state (lock changes, PR linking) and the latest run's
  // result so the page re-renders without a reload.
  let { params = {} }: { params?: Record<string, string> } = $props();
  const loopName = $derived(params.loop ?? "");
  const issueNum = $derived(parseInt(params.issue ?? "0", 10));

  let issue = $state<IssueView | null>(null);
  let runs = $state<RunView[]>([]);
  let totalRuns = $state(0);
  let loading = $state(true);
  let pulsing = $state(false);
  let pageSize = 5;

  async function reload() {
    if (!loopName || !issueNum) return;
    loading = true;
    try {
      const d: IssueDetail = await api.issue(loopName, issueNum);
      issue = d.issue;
      runs = d.runs;
      totalRuns = d.totalRuns;
      // First-page size — used by the "Show older runs" button so we
      // ask for the next window starting at the right offset.
      pageSize = d.runs.length || pageSize;
    } catch (e) {
      if (!(e instanceof ApiError) || e.status !== 401) {
        setFlash(
          "danger",
          `Failed to load issue: ${e instanceof Error ? e.message : String(e)}`,
        );
      }
    } finally {
      loading = false;
    }
  }

  async function loadMore() {
    try {
      const page = await api.issueRuns(loopName, issueNum, runs.length, 10);
      runs = [...runs, ...page.runs];
      totalRuns = page.totalRuns;
    } catch (e) {
      setFlash(
        "danger",
        `Failed to load older runs: ${e instanceof Error ? e.message : String(e)}`,
      );
    }
  }

  function flashLive() {
    pulsing = true;
    setTimeout(() => (pulsing = false), 1500);
  }

  onMount(() => {
    void reload();
    const offIssue = subscribe("issue", (iv) => {
      if (iv.number !== issueNum) return;
      issue = iv;
      flashLive();
    });
    const offRun = subscribe("run", (rv) => {
      if (rv.loopName !== loopName || rv.issueNum !== issueNum) return;
      const idx = runs.findIndex((r) => r.name === rv.name);
      if (idx >= 0) {
        runs[idx] = rv;
        runs = [...runs];
      } else {
        // A brand-new run for this issue — prepend so newest-first
        // ordering holds. The accordion accordion-button click handlers
        // are scoped per run, so adding one item does not disturb the
        // others' open state.
        runs = [rv, ...runs];
        totalRuns = totalRuns + 1;
      }
      flashLive();
    });
    return () => {
      offIssue();
      offRun();
    };
  });

  function rateLimitText(iv: IssueView): string {
    const win = iv.rateLimitWindowSeconds;
    let label: string;
    if (win < 60) label = `${win}s`;
    else if (win < 3600) label = `${Math.floor(win / 60)}m`;
    else if (win < 86400) label = `${Math.floor(win / 3600)}h`;
    else label = `${Math.floor(win / 86400)}d`;
    return `${iv.rateLimitCount}/${iv.rateLimitMax} in last ${label}`;
  }

  // Accordion open-state per run, keyed by run.id. The first run of the
  // first page comes pre-expanded from the server (RunView.expanded).
  let openRuns = $state<Record<string, boolean>>({});
  function toggle(id: string) {
    openRuns[id] = !openRuns[id];
    openRuns = { ...openRuns };
  }
  function isOpen(rv: RunView): boolean {
    if (openRuns[rv.id] !== undefined) return openRuns[rv.id];
    return rv.expanded;
  }
</script>

<Layout title="Issue #{issueNum}">
  <nav aria-label="breadcrumb">
    <ol class="breadcrumb">
      <li class="breadcrumb-item"><a href="#/">Dashboard</a></li>
      <li class="breadcrumb-item">
        <a href="#/loops/{loopName}">{loopName}</a>
      </li>
      <li class="breadcrumb-item active">Issue #{issueNum}</li>
    </ol>
  </nav>

  {#if loading && !issue}
    <p class="text-muted">Loading…</p>
  {/if}

  {#if issue}
    {@const iv = issue}
    <h1 class="mb-3" class:live-pulse={pulsing}>
      Issue #{iv.number}
      {#if iv.issueURL}
        <a
          href={iv.issueURL}
          target="_blank"
          rel="noopener noreferrer"
          class="ms-2 fs-6 align-middle"
          title="Open issue #{iv.number} on the forge">view on forge ↗</a
        >
      {/if}
    </h1>

    <dl class="row">
      <dt class="col-sm-3">Prompt</dt>
      <dd class="col-sm-9">{iv.prompt || "—"}</dd>

      <dt class="col-sm-3">Lock</dt>
      <dd class="col-sm-9">
        {#if iv.hasLock}
          <span class={iv.lockLive ? "lock-live" : "lock-stale"}>
            {iv.lockLive ? "live" : "stale"} — PID {iv.lockPID} (match
            {iv.lockMatch})
          </span>
        {:else}
          —
        {/if}
      </dd>

      <dt class="col-sm-3">Rate limit</dt>
      <dd class="col-sm-9">{rateLimitText(iv)}</dd>

      {#if iv.planPRURL}
        <dt class="col-sm-3">Plan PR</dt>
        <dd class="col-sm-9">
          <a href={iv.planPRURL} target="_blank" rel="noopener noreferrer"
            >#{iv.planPRNumber} ↗</a
          >
        </dd>
      {/if}

      {#if iv.codePRURL}
        <dt class="col-sm-3">Code PR</dt>
        <dd class="col-sm-9">
          <a href={iv.codePRURL} target="_blank" rel="noopener noreferrer"
            >#{iv.codePRNumber} ↗</a
          >
        </dd>
      {/if}
    </dl>

    {#if iv.hasLock && iv.lockLive && iv.hasLatestRun}
      <div
        class="alert alert-warning d-flex align-items-center justify-content-between"
        role="status"
      >
        <span>
          <span class="badge text-bg-danger me-2">● live</span>
          Agent run in progress —
          <code>{iv.latestRun}</code> · PID {iv.lockPID}. Updates stream in
          via SSE.
        </span>
      </div>
    {/if}

    <h2 class="h4 mt-4">Runs</h2>
    {#if runs.length === 0}
      <div class="alert alert-info" role="status">
        <p class="mb-1">
          <strong>No runs recorded yet.</strong> agentloop will launch the
          agent for this issue at the next tick, provided the issue still
          carries a prompt's <code>InputLabel</code> and is below the
          per-issue rate limit.
        </p>
      </div>
    {:else}
      <div class="accordion" id="runs">
        {#each runs as rv (rv.id)}
          {@const open = isOpen(rv)}
          <div class="accordion-item">
            <h2 class="accordion-header">
              <button
                class="accordion-button {open ? '' : 'collapsed'}"
                type="button"
                aria-expanded={open}
                onclick={() => toggle(rv.id)}
              >
                <span class="me-3">{rv.name}</span>
                <small class="text-muted me-3">
                  <RelativeTime value={rv.start} />
                </small>
                {#if rv.result}
                  {#if rv.result.success}
                    <span class="badge text-bg-success">success</span>
                  {:else}
                    <span class="badge text-bg-danger">incomplete</span>
                  {/if}
                {:else}
                  <span class="badge text-bg-secondary">no output</span>
                {/if}
              </button>
            </h2>
            {#if open}
              <div class="accordion-collapse collapse show">
                <div class="accordion-body">
                  {#if rv.result}
                    <dl class="row mb-0">
                      <dt class="col-sm-3">Stop reason</dt>
                      <dd class="col-sm-9">{rv.result.stopReason || "—"}</dd>

                      <dt class="col-sm-3">Route</dt>
                      <dd class="col-sm-9">{rv.result.route || "—"}</dd>

                      {#if rv.result.errorMessage}
                        <dt class="col-sm-3">Error</dt>
                        <dd class="col-sm-9">
                          <pre class="bg-light p-2">{rv.result.errorMessage}</pre>
                        </dd>
                      {/if}

                      {#if rv.result.text}
                        <dt class="col-sm-3">Final message</dt>
                        <dd class="col-sm-9">
                          <pre class="bg-light p-2">{rv.result.text}</pre>
                        </dd>
                      {/if}

                      <dt class="col-sm-3">Transcript</dt>
                      <dd class="col-sm-9">
                        <a
                          href="#/loops/{loopName}/issues/{issueNum}/runs/{rv.name}"
                          >View full transcript →</a
                        >
                      </dd>
                    </dl>
                  {:else}
                    <p class="text-muted mb-1">
                      No parseable result. Run directory may still be in
                      flight, or the agent never produced JSON output.
                    </p>
                    <p class="mb-0">
                      <a
                        href="#/loops/{loopName}/issues/{issueNum}/runs/{rv.name}"
                        >View transcript →</a
                      >
                    </p>
                  {/if}
                </div>
              </div>
            {/if}
          </div>
        {/each}
      </div>
      {#if totalRuns > runs.length}
        <button
          type="button"
          class="btn btn-outline-secondary mt-3"
          onclick={loadMore}
        >
          Show older runs ({totalRuns - runs.length} more)
        </button>
      {/if}
    {/if}
  {/if}
</Layout>
