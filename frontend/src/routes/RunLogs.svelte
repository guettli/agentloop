<script lang="ts">
  import { api, type RunDetail } from "../lib/api/client";
  import { links } from "../lib/router";

  let { loop, number, run }: { loop: string; number: number; run: string } = $props();

  let detail = $state<RunDetail | null>(null);
  let error = $state<string | null>(null);

  async function load() {
    try {
      detail = await api.getRun(loop, number, run);
      error = null;
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    }
  }

  $effect(() => {
    void loop;
    void number;
    void run;
    load();
  });
</script>

<div class="crumbs">
  <a href={links.dashboard()}>Dashboard</a> /
  <a href={links.loop(loop)}>{loop}</a> /
  <a href={links.issue(loop, number)}>#{number}</a> /
  <a href={links.run(loop, number, run)}>{run}</a> /
  logs
</div>

{#if error}<p class="error">{error}</p>{/if}

{#if detail}
  {@const r = detail}
  {@const hasAnyLog = !!(r.stderrTail || r.podLogTail || r.podEventsTail)}
  <h2 style="margin:0">Worker logs · {r.name}</h2>
  <p class="muted">Repo: {r.loopName} · Issue: #{r.issueNum}</p>

  {#if !hasAnyLog}
    <div class="card" style="margin-top:1rem">
      <p class="muted">
        No worker logs were captured for this run. This is expected for runs
        that finished before per-run diagnostics were captured on every path,
        or when the dispatcher had already GC'd the worker Pod by the time
        the loop tried to read its log.
      </p>
    </div>
  {/if}

  {#if r.stderrTail}
    <div class="card" style="margin-top:1rem">
      <div class="row" style="justify-content:space-between;align-items:baseline">
        <h3 style="margin:0">Stderr</h3>
        <a
          href={api.runFileURL(loop, number, run, "stderr")}
          target="_blank"
          rel="noopener"
        >
          Download raw
        </a>
      </div>
      <p class="muted" style="margin-top:0.4rem">
        {#if r.stderrTruncated}
          Showing the last chunk of the worker's captured stderr.
        {:else}
          Worker's captured stderr.
        {/if}
      </p>
      <pre class="pre">{r.stderrTail}</pre>
    </div>
  {/if}

  {#if r.podLogTail}
    <div class="card" style="margin-top:1rem">
      <div class="row" style="justify-content:space-between;align-items:baseline">
        <h3 style="margin:0">Worker log</h3>
        <a
          href={api.runFileURL(loop, number, run, "worker-pod.log")}
          target="_blank"
          rel="noopener"
        >
          Download raw
        </a>
      </div>
      <p class="muted" style="margin-top:0.4rem">
        {#if r.podLogTruncated}
          Showing the last chunk of the worker's log.
        {:else}
          Worker's stdout+stderr, captured by the dispatcher.
        {/if}
      </p>
      <pre class="pre">{r.podLogTail}</pre>
    </div>
  {/if}

  {#if r.podEventsTail}
    <div class="card" style="margin-top:1rem">
      <div class="row" style="justify-content:space-between;align-items:baseline">
        <h3 style="margin:0">Worker events</h3>
        <a
          href={api.runFileURL(loop, number, run, "worker-pod-events.txt")}
          target="_blank"
          rel="noopener"
        >
          Download raw
        </a>
      </div>
      <p class="muted" style="margin-top:0.4rem">
        {#if r.podEventsTruncated}
          Showing the last chunk of worker events.
        {:else}
          Infrastructure events recovered alongside the worker log.
        {/if}
      </p>
      <pre class="pre">{r.podEventsTail}</pre>
    </div>
  {/if}
{/if}
