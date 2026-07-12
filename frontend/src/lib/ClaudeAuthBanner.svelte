<script lang="ts">
  // Global "Claude authentication expired" banner. Renders whenever the
  // daemon's subscription OAuth token is missing or expired — the state in
  // which every agent run fails with authentication_failed. Links to the
  // self-service reconnect page so the operator can re-auth without shelling
  // into the pod. Hides itself once a reconnect refreshes the token.
  import { links } from "./router";
  import { claudeAuthState, needsReconnect } from "./claudeAuth.svelte";

  const show = $derived(needsReconnect(claudeAuthState.status));
  const expired = $derived(claudeAuthState.status?.expired ?? false);
  const connected = $derived(claudeAuthState.status?.connected ?? false);
  // A token that is present and unexpired but still rejected by every run: the
  // loops are parked in an auth hold. Name that state explicitly rather than
  // claiming the token "expired", which the file says it has not (issue #794).
  const rejected = $derived(
    (claudeAuthState.status?.authHold ?? false) && connected && !expired,
  );
  const heldLoops = $derived(claudeAuthState.status?.authHoldLoops ?? []);

  const headline = $derived(
    rejected
      ? "Claude authentication is being rejected"
      : expired
        ? "Claude authentication expired"
        : "Claude authentication not connected",
  );
</script>

{#if show}
  <div class="claudeauth-banner" role="status" aria-live="polite">
    <strong>{headline}</strong>
    {#if rejected}
      — agent runs are failing with “needs reconnect” even though the stored
      token has not expired.
      {#if heldLoops.length > 0}
        Paused: {heldLoops.join(", ")}.
      {/if}
    {:else}
      — agent runs cannot reach the Claude API until you reconnect.
    {/if}
    <a class="reconnect-link" href={links.reconnect()}>Reconnect Claude →</a>
  </div>
{/if}

<style>
  .claudeauth-banner {
    background: #fdecea;
    color: #611a15;
    border-bottom: 1px solid #e0a29b;
    padding: 0.5rem 1rem;
    font-size: 0.9rem;
  }
  .reconnect-link {
    margin-left: 0.5rem;
    font-weight: 600;
    color: #611a15;
    white-space: nowrap;
  }
</style>
