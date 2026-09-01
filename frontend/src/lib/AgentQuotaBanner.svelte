<script lang="ts">
  // Global "agent hit the Anthropic quota" banner (issue #909). Renders
  // whenever at least one loop is parked in a rate-limit cooldown — the state
  // in which every agent run against that account fails until the reset. The
  // countdown ticks locally so operators can see when the loop is expected to
  // resume without having to refresh.
  //
  // Similar in spirit to ClaudeAuthBanner (which handles auth holds, a
  // different failure mode with the same "at the top of the UI, unmissable"
  // requirement) and RateLimitBanner (which does the same for the forge).
  import { onMount } from "svelte";
  import { agentQuotaState, refreshAgentQuota } from "./agentQuota.svelte";
  import { formatCountdown } from "./rateLimits.svelte";

  let now = $state(new Date());

  onMount(() => {
    // A short local tick so the countdown updates in-place; we do not fetch
    // from the daemon on every tick — the visible remaining time is derived
    // client-side from the status snapshot.
    const clockID = window.setInterval(() => (now = new Date()), 1000);
    // Refresh the daemon-derived status periodically so the banner appears
    // when a new cooldown starts (or clears) without waiting for a page
    // reload. The 30s cadence matches "quick enough to notice, cheap enough
    // to leave open" and is comparable to the SSE poller interval.
    const refreshID = window.setInterval(() => {
      void refreshAgentQuota();
    }, 30_000);
    return () => {
      window.clearInterval(clockID);
      window.clearInterval(refreshID);
    };
  });

  const status = $derived(agentQuotaState.status);
  const active = $derived(!!status?.active);
  const soonest = $derived(status?.soonestLimitedUntil ?? "");
  const loops = $derived(status?.loops ?? []);

  // The weekly cap resets days out, not hours — give it its own heading so an
  // operator does not read a week-long park as a routine hourly cooldown
  // (issue #1145).
  const weekly = $derived(status?.scope === "weekly");
  const heading = $derived(
    weekly ? "Claude weekly limit reached" : "Claude API rate-limited",
  );
  // Claude's own message, echoed verbatim so the operator sees exactly what was
  // reported rather than only our derived countdown (issue #1145).
  const message = $derived(status?.message ?? "");

  // A cooldown that has already elapsed on the browser clock: the daemon
  // will clear it on its next tick, so hide the banner immediately rather
  // than showing "resumes in 0s" for up to 30s while we wait to refresh.
  const stillLimited = $derived.by(() => {
    if (!active || !soonest) return false;
    const t = new Date(soonest).getTime();
    if (!isFinite(t)) return false;
    return t > now.getTime();
  });
  const show = $derived(active && stillLimited);
</script>

{#if show}
  <div class="agentquota-banner" role="status" aria-live="polite">
    <strong>{heading}</strong> — the agent hit the Anthropic quota; runs resume
    in
    <span class="countdown">{formatCountdown(soonest, now)}</span>
    <span class="muted">
      ({loops.length} loop{loops.length === 1 ? "" : "s"} paused{#if loops.length > 0}: {loops.map((l) => l.name).join(", ")}{/if})
    </span>
    {#if message}
      <div class="original">{message}</div>
    {/if}
  </div>
{/if}

<style>
  .agentquota-banner {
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
  .original {
    margin-top: 0.25rem;
    font-style: italic;
    opacity: 0.85;
  }
</style>
