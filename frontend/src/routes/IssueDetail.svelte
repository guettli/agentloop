<script lang="ts">
  import { onMount } from "svelte";
  import { api, ApiError, type IssueDetail, type LoopView } from "../lib/api/client";
  import { on, type FeedbackReceived } from "../lib/sse";
  import { links } from "../lib/router";
  import { forgeConnected } from "../lib/state.svelte";

  let { loop, number }: { loop: string; number: number } = $props();

  let detail = $state<IssueDetail | null>(null);
  let prompts = $state<string[]>([]);
  let error = $state<string | null>(null);
  let busy = $state(false);
  let comment = $state("");
  let toast = $state<string | null>(null);
  let toastTimer: ReturnType<typeof setTimeout> | undefined;

  async function load() {
    try {
      detail = await api.getIssue(loop, number);
      error = null;
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    }
  }

  async function loadPrompts() {
    try {
      const loops: LoopView[] = await api.listLoops();
      prompts = loops.find((l) => l.name === loop)?.prompts ?? [];
    } catch {
      prompts = [];
    }
  }

  $effect(() => {
    void loop;
    void number;
    load();
    loadPrompts();
  });

  onMount(() => {
    const offIssue = on("issue", () => load());
    const offFeedback = on("feedback-received", (data) => {
      const f = data as FeedbackReceived;
      if (f && f.loop === loop && f.number === number) flash("Picked up — agent is on it");
    });
    return () => {
      offIssue();
      offFeedback();
    };
  });

  function flash(msg: string) {
    toast = msg;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => (toast = null), 4000);
  }

  // Whether a live agent currently owns this issue — actions that move the
  // issue are disabled while it does, matching the loop's own locking.
  let running = $derived(!!detail && detail.issue.hasLock && detail.issue.lockLive);

  function guarded(fn: () => Promise<void>) {
    return async () => {
      if (!forgeConnected()) {
        window.dispatchEvent(new Event("open-forge-connect"));
        return;
      }
      busy = true;
      error = null;
      try {
        await fn();
      } catch (e) {
        if (e instanceof ApiError && e.code === "forge-not-connected") {
          window.dispatchEvent(new Event("open-forge-connect"));
        } else {
          error = e instanceof Error ? e.message : String(e);
        }
      } finally {
        busy = false;
      }
    };
  }

  const doTransition = (to: string) =>
    guarded(async () => {
      await api.transition(loop, number, to);
      flash(`Moved to ${to}`);
      await load();
    });

  const doUrgent = guarded(async () => {
    await api.markUrgent(loop, number);
    flash("Marked urgent");
  });
  const doClearUrgent = guarded(async () => {
    await api.clearUrgent(loop, number);
    flash("Urgent cleared");
  });
  const doAbandon = guarded(async () => {
    await api.abandon(loop, number);
    flash("Loop state removed");
    await load();
  });
  const doComment = guarded(async () => {
    const text = comment.trim();
    if (!text) return;
    await api.comment(loop, number, text);
    comment = "";
    flash("Comment posted");
  });
</script>

<div class="crumbs">
  <a href={links.dashboard()}>Dashboard</a> /
  <a href={links.loop(loop)}>{loop}</a> / #{number}
</div>

{#if error}<p class="error">{error}</p>{/if}

{#if detail}
  {@const iv = detail.issue}
  <div class="row" style="justify-content:space-between;align-items:flex-start">
    <h2 style="margin:0">#{iv.number} <span class="muted">({iv.prompt || "no prompt"})</span></h2>
    {#if running}<span class="badge accent">agent running</span>{/if}
  </div>

  <div class="row" style="gap:1rem;flex-wrap:wrap;margin:0.5rem 0 1rem">
    <a href={iv.issueURL} target="_blank" rel="noreferrer">Open issue ↗</a>
    {#if iv.planPRURL}<a href={iv.planPRURL} target="_blank" rel="noreferrer">Plan PR #{iv.planPRNumber} ↗</a>{/if}
    {#if iv.codePRURL}<a href={iv.codePRURL} target="_blank" rel="noreferrer">Code PR #{iv.codePRNumber} ↗</a>{/if}
  </div>

  {#if !forgeConnected()}
    <div class="card" style="margin-bottom:1rem">
      <span class="muted">Connect your forge account to act on this issue. </span>
      <button class="primary" onclick={() => window.dispatchEvent(new Event("open-forge-connect"))}>
        Connect forge
      </button>
    </div>
  {/if}

  <div class="card">
    <h3>Actions</h3>
    <div class="muted" style="margin-bottom:0.4rem">Move to state:</div>
    <div class="actions">
      {#each prompts as p (p)}
        <button onclick={doTransition(p)} disabled={busy || running}>{p}</button>
      {/each}
      {#if prompts.length === 0}<span class="muted">no prompts configured</span>{/if}
    </div>
    <div class="actions">
      <button onclick={doUrgent} disabled={busy}>Mark urgent</button>
      <button onclick={doClearUrgent} disabled={busy}>Clear urgent</button>
      <button onclick={doAbandon} disabled={busy || running}>Abandon (strip loop state)</button>
    </div>
  </div>

  <div class="card" style="margin-top:1rem">
    <h3>Feedback</h3>
    <textarea bind:value={comment} placeholder="Comment as your forge user…" disabled={busy}></textarea>
    <div class="actions">
      <button class="primary" onclick={doComment} disabled={busy || !comment.trim()}>
        Post comment
      </button>
    </div>
  </div>

  <div class="card" style="margin-top:1rem">
    <h3>Latest runs</h3>
    {#if detail.runs.length === 0}
      <p class="muted">No runs yet.</p>
    {:else}
      <table>
        <thead><tr><th>Run</th><th>Started</th><th>Result</th></tr></thead>
        <tbody>
          {#each detail.runs as run (run.id)}
            <tr>
              <td>{run.name}</td>
              <td class="muted">{new Date(run.start).toLocaleString()}</td>
              <td>
                {#if run.result?.success}
                  <span class="badge green">success</span>
                {:else if run.result}
                  <span class="badge red">{run.result.errorKind || "failed"}</span>
                {:else}
                  <span class="muted">—</span>
                {/if}
              </td>
            </tr>
          {/each}
        </tbody>
      </table>
      {#if detail.totalRuns > detail.runs.length}
        <p class="muted">Showing {detail.runs.length} of {detail.totalRuns} runs.</p>
      {/if}
    {/if}
  </div>
{/if}

{#if toast}
  <div class="toast">{toast}</div>
{/if}
