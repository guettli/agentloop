<script lang="ts">
  // Global "review lane parked" banner. Renders whenever at least one loop's
  // review lane is parked — the state in which the reviewing agent cannot start
  // at all, so no pull request on that loop is reviewed while coding continues.
  //
  // Similar in spirit to ClaudeAuthBanner and AgentQuotaBanner (same "at the top
  // of the UI, unmissable" requirement), but there is no resume countdown: a
  // park is not time-based, it clears only when the reviewer is fixed (its
  // credentials, its model id, or the prompt's tool:) and a review run succeeds.
  // So the banner names the loop(s), the agent, and the cause instead of a timer.
  import { onMount } from "svelte";
  import { reviewHoldState, refreshReviewHolds } from "./reviewHold.svelte";

  onMount(() => {
    // Refresh periodically so the banner appears when a lane parks (and clears
    // when a review succeeds) without a page reload. 30s matches the other
    // daemon-derived banners.
    const refreshID = window.setInterval(() => {
      void refreshReviewHolds();
    }, 30_000);
    return () => window.clearInterval(refreshID);
  });

  const status = $derived(reviewHoldState.status);
  const loops = $derived(status?.loops ?? []);
  const show = $derived(!!status?.active && loops.length > 0);
  const names = $derived(loops.map((l) => l.name).join(", "));
  // A single agent across the parked lanes is the common case (one reviewer
  // config shared by the fleet); name it in the heading when unambiguous.
  const agents = $derived([...new Set(loops.map((l) => l.agent).filter(Boolean))]);
  const soleAgent = $derived(agents.length === 1 ? agents[0] : "");
  // The cause is shared when every parked lane reports the same detail (the
  // usual case: one broken reviewer config). Echo it verbatim like the quota
  // banner echoes Claude's message.
  const details = $derived([...new Set(loops.map((l) => l.detail).filter(Boolean))]);
  const soleDetail = $derived(details.length === 1 ? details[0] : "");
</script>

{#if show}
  <div class="reviewhold-banner" role="status" aria-live="polite">
    <strong>Review lane parked</strong> — the reviewing agent{#if soleAgent}
      (<code>{soleAgent}</code>){/if} cannot start, so no pull request is being
    reviewed on
    <span class="loops">{loops.length} loop{loops.length === 1 ? "" : "s"}: {names}</span>.
    Coding continues; nothing is escalated. Fix the reviewing agent — its
    credentials, its model id, or the prompt's <code>tool:</code> — and the lane
    releases itself once a review run succeeds.
    {#if soleDetail}
      <div class="cause">{soleDetail}</div>
    {/if}
  </div>
{/if}

<style>
  .reviewhold-banner {
    background: #fdeef0;
    color: #6a1b2a;
    border-bottom: 1px solid #e3a3ad;
    padding: 0.5rem 1rem;
    font-size: 0.9rem;
  }
  .loops {
    font-weight: 600;
  }
  .cause {
    margin-top: 0.25rem;
    font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
    font-size: 0.82rem;
    opacity: 0.85;
    word-break: break-word;
  }
</style>
