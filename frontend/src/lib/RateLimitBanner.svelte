<script lang="ts">
  // Global "forge rate-limited" banner (issue #511). Renders only when the
  // daemon's in-memory tracker has at least one active cooldown; the
  // countdown ticks in the browser via a 1s clock so the operator can see
  // when the next loop tick can resume forge calls. Hides automatically
  // once every cooldown has cleared.
  import { onMount } from "svelte";
  import {
    rateLimitState,
    formatCountdown,
    forgeLabelFromRepo,
  } from "./rateLimits.svelte";

  let now = $state(new Date());

  onMount(() => {
    const id = window.setInterval(() => (now = new Date()), 1000);
    return () => window.clearInterval(id);
  });

  // The soonest reset across all active entries — the banner countdown
  // shows that one because it's the next moment the daemon will retry.
  const soonest = $derived.by(() => {
    const arr = rateLimitState.view.active;
    if (arr.length === 0) return null;
    let pick = arr[0];
    for (const e of arr) {
      if (!e.limitedUntil) continue;
      if (!pick.limitedUntil || new Date(e.limitedUntil) < new Date(pick.limitedUntil)) {
        pick = e;
      }
    }
    return pick;
  });

  // Name the concrete forge in the banner heading (issue #611). When
  // multiple loops are throttled against different backends we fall back to
  // "Forge" so the label stays truthful; in practice a deployment usually
  // targets one host and the specific name is what operators want to see.
  const forgeLabel = $derived.by(() => {
    const arr = rateLimitState.view.active;
    if (arr.length === 0) return "Forge";
    const first = forgeLabelFromRepo(arr[0].repo);
    for (const e of arr) {
      if (forgeLabelFromRepo(e.repo) !== first) return "Forge";
    }
    return first;
  });
</script>

{#if soonest}
  <div class="ratelimit-banner" role="status" aria-live="polite">
    <strong>{forgeLabel} rate-limited</strong> — resumes in
    <span class="countdown">{formatCountdown(soonest.limitedUntil, now)}</span>
    <span class="muted">
      ({rateLimitState.view.active.length}
      loop{rateLimitState.view.active.length === 1 ? "" : "s"} affected; kind:
      {soonest.kind})
    </span>
  </div>
{/if}

<style>
  .ratelimit-banner {
    background: #fff7e0;
    color: #5a3d00;
    border-bottom: 1px solid #e3c870;
    padding: 0.5rem 1rem;
    font-size: 0.9rem;
  }
  .countdown {
    font-variant-numeric: tabular-nums;
    font-weight: 600;
  }
  .muted {
    opacity: 0.75;
    margin-left: 0.5rem;
  }
</style>
