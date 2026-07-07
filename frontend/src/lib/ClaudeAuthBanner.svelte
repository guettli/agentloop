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
</script>

{#if show}
  <div class="claudeauth-banner" role="status" aria-live="polite">
    <strong>Claude authentication {expired ? "expired" : "not connected"}</strong>
    — agent runs cannot reach the Claude API until you reconnect.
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
