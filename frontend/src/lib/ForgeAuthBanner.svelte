<script lang="ts">
  // Global "forge token unauthorized / expiring soon" banner (issue #973). The
  // daemon authenticates every loop's forge calls with one shared PAT; when it
  // expires or is revoked every loop 401s at once and the tick counter simply
  // stops moving. This banner is the unmissable signal that used to be missing:
  // a red action-required variant once calls come back 401, and a softer yellow
  // variant while the token is still valid but within a week of expiry.
  //
  // Same shape as ClaudeAuthBanner (auth holds) and AgentQuotaBanner (quota
  // cooldowns). There is no self-service reconnect for a forge PAT — the
  // operator rotates it out of band — so the banner is informational rather
  // than a link to a reconnect page.
  import { onMount } from "svelte";
  import { forgeAuthState, refreshForgeAuth } from "./forgeAuth.svelte";

  onMount(() => {
    // Refresh periodically so the banner appears when the token starts 401ing
    // (or nears expiry) and clears once it recovers, without a page reload. The
    // 30s cadence matches AgentQuotaBanner.
    const refreshID = window.setInterval(() => {
      void refreshForgeAuth();
    }, 30_000);
    return () => window.clearInterval(refreshID);
  });

  const status = $derived(forgeAuthState.status);
  const unauthorized = $derived(!!status?.unauthorized);
  // Only warn about an approaching expiry when the token is not already 401ing:
  // the action-required banner takes precedence.
  const expiringSoon = $derived(
    !unauthorized && (status?.expiringSoon ?? false),
  );
  const show = $derived(unauthorized || expiringSoon);
  const loops = $derived(status?.unauthorizedLoops ?? []);
  const daysLeft = $derived(status?.daysUntilExpiry ?? 0);

  const headline = $derived(
    expiringSoon ? "Forge token expires soon" : "Forge token unauthorized",
  );
</script>

{#if show}
  <div
    class="forgeauth-banner"
    class:warning={expiringSoon}
    role="status"
    aria-live="polite"
  >
    <strong>{headline}</strong>
    {#if expiringSoon}
      — the shared forge token expires
      {daysLeft === 0
        ? "in less than a day"
        : daysLeft === 1
          ? "tomorrow"
          : `in ${daysLeft} days`}. Rotate it at a convenient time to avoid a
      fleet-wide stall.
    {:else}
      — the forge is rejecting the shared token with a 401; it is invalid,
      revoked or expired. Every loop using it is stalled until it is rotated.
      {#if loops.length > 0}
        Affected: {loops.join(", ")}.
      {/if}
    {/if}
  </div>
{/if}

<style>
  .forgeauth-banner {
    background: #fdecea;
    color: #611a15;
    border-bottom: 1px solid #e0a29b;
    padding: 0.5rem 1rem;
    font-size: 0.9rem;
  }
  .forgeauth-banner.warning {
    background: #fff8e1;
    color: #6b4a00;
    border-bottom-color: #e6c86b;
  }
</style>
