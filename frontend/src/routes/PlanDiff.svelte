<script lang="ts">
  import { onMount } from "svelte";
  import { api, type PlanDiff as PlanDiffPayload } from "../lib/api/client";
  import { links } from "../lib/router";
  import { diffLines, type DiffLine } from "../lib/diff";

  let { loop, number }: { loop: string; number: number } = $props();

  let payload = $state<PlanDiffPayload | null>(null);
  let error = $state<string | null>(null);
  let loading = $state(true);

  async function load() {
    loading = true;
    try {
      payload = await api.getPlanDiff(loop, number);
      error = null;
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    } finally {
      loading = false;
    }
  }

  $effect(() => {
    void loop;
    void number;
    load();
  });

  onMount(load);

  let diff = $derived<DiffLine[]>(
    payload ? diffLines(payload.prev, payload.current) : [],
  );

  // Summarise +/- counts so the page header states how much actually changed
  // — useful when a long plan only has a few edits buried in the middle.
  let stats = $derived.by(() => {
    let added = 0;
    let removed = 0;
    for (const d of diff) {
      if (d.op === "add") added++;
      else if (d.op === "del") removed++;
    }
    return { added, removed };
  });
</script>

<div class="crumbs">
  <a href={links.dashboard()}>Dashboard</a> /
  <a href={links.loop(loop)}>{loop}</a> /
  <a href={links.issue(loop, number)}>#{number}</a> / plan-diff
</div>

<h2>#{number} — plan diff</h2>

{#if error}<p class="error">{error}</p>{/if}
{#if loading && !payload}<p class="muted">Loading…</p>{/if}

{#if payload}
  {#if !payload.prev}
    <div class="card">
      <p class="muted">
        No earlier plan revision has been recorded for this issue yet — the
        agent only snapshots a previous version when it revises the plan in
        response to feedback. Showing the current plan below.
      </p>
    </div>
    <div class="card">
      <h3>Current plan</h3>
      <pre class="pre">{payload.current}</pre>
    </div>
  {:else}
    <div class="card summary">
      <span class="badge green">+{stats.added}</span>
      <span class="badge red">−{stats.removed}</span>
      <span class="muted">
        Comparing the plan block against the previous revision.
      </span>
    </div>
    <div class="card">
      <div class="diff" role="table" aria-label="unified plan diff">
        {#each diff as line, i (i)}
          <div class="row {line.op}" role="row">
            <span class="gutter" role="cell" aria-hidden="true">
              {line.op === "add" ? "+" : line.op === "del" ? "−" : " "}
            </span>
            <span class="text" role="cell">{line.text || " "}</span>
          </div>
        {/each}
      </div>
    </div>
  {/if}
{/if}

<style>
  .summary {
    display: flex;
    gap: 0.5rem;
    align-items: center;
    flex-wrap: wrap;
    margin-bottom: 1rem;
  }
  .diff {
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 0.9em;
    line-height: 1.4;
    white-space: pre;
    overflow-x: auto;
  }
  .diff .row {
    display: flex;
    gap: 0.5rem;
  }
  .diff .gutter {
    flex: 0 0 1.5rem;
    text-align: center;
    color: var(--muted, #777);
    user-select: none;
  }
  .diff .text {
    flex: 1 1 auto;
    white-space: pre-wrap;
    word-break: break-word;
  }
  .diff .row.add {
    background: color-mix(in srgb, var(--green, #2fa46b) 15%, transparent);
  }
  .diff .row.del {
    background: color-mix(in srgb, var(--red, #d94848) 15%, transparent);
  }
  .diff .row.add .gutter {
    color: var(--green, #2fa46b);
  }
  .diff .row.del .gutter {
    color: var(--red, #d94848);
  }
</style>
