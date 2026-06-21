<script lang="ts">
  import { onMount } from "svelte";
  import { api, type IssueView } from "../lib/api/client";
  import { on } from "../lib/sse";
  import { links, navigate } from "../lib/router";

  let { loop }: { loop: string } = $props();

  let issues = $state<IssueView[]>([]);
  let error = $state<string | null>(null);
  let loading = $state(true);

  async function load() {
    loading = true;
    try {
      issues = await api.listIssues(loop);
      error = null;
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    } finally {
      loading = false;
    }
  }

  // Reload whenever the route's loop changes.
  $effect(() => {
    void loop;
    load();
  });

  onMount(() =>
    // Any issue change refreshes the list; cheap enough for a single loop view.
    on("issue", () => load()),
  );

  function statusOf(iv: IssueView): { label: string; cls: string } {
    if (iv.hasLock && iv.lockLive) return { label: "running", cls: "accent" };
    if (iv.hasLock && !iv.lockLive) return { label: "stale lock", cls: "red" };
    if (iv.result && !iv.result.success) return { label: "failed", cls: "red" };
    if (iv.result && iv.result.success) return { label: "done", cls: "green" };
    return { label: "idle", cls: "grey" };
  }
</script>

<div class="crumbs"><a href={links.dashboard()}>Dashboard</a> / {loop}</div>
<h2>{loop}</h2>

{#if error}<p class="error">{error}</p>{/if}
{#if loading && issues.length === 0}
  <p class="muted">Loading…</p>
{/if}

{#if issues.length > 0}
  <table>
    <thead>
      <tr><th>#</th><th>State</th><th>Status</th><th>Latest run</th></tr>
    </thead>
    <tbody>
      {#each issues as iv (iv.number)}
        {@const st = statusOf(iv)}
        {@const loopLabel = iv.labels.find((l) => l.startsWith("loop/"))}
        <tr class="clickable" onclick={() => navigate(links.issue(loop, iv.number).slice(1))}>
          <td>{iv.number}</td>
          <td>
            {#if loopLabel}<span class="badge accent">{loopLabel}</span>{:else}<span class="muted">{iv.prompt || "—"}</span>{/if}
            {#if iv.labels.includes("Urgent")}<span class="badge amber">Urgent</span>{/if}
          </td>
          <td><span class="badge {st.cls}">{st.label}</span></td>
          <td class="muted">
            {iv.hasLatestRun ? new Date(iv.latestRunStart).toLocaleString() : "—"}
          </td>
        </tr>
      {/each}
    </tbody>
  </table>
{:else if !loading}
  <p class="muted">No issues tracked in this loop yet.</p>
{/if}
