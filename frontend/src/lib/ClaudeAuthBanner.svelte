<script lang="ts">
  // Global "Claude authentication expired" banner. Renders whenever the
  // daemon's subscription OAuth token is missing or expired — the state in
  // which every agent run fails with authentication_failed. Links to the
  // self-service reconnect page so the operator can re-auth without shelling
  // into the pod. Hides itself once a reconnect refreshes the token.
  //
  // A softer yellow variant renders when the token is still valid but only a
  // few days from expiry (issue #966) so operators can re-auth at a
  // convenient time instead of waking up to a stalled queue.
  import { links, route } from "./router";
  import { claudeAuthState, needsReconnect } from "./claudeAuth.svelte";

  const needsAction = $derived(needsReconnect(claudeAuthState.status));
  const expiringSoon = $derived(
    !needsAction && (claudeAuthState.status?.expiringSoon ?? false),
  );
  const show = $derived(needsAction || expiringSoon);
  // Snapshot the page the user is currently on so the reconnect page can send
  // them back after a successful re-auth (issue #891). Reading `$route`
  // establishes reactivity — the banner spans the whole SPA and the link
  // needs to track wherever the user has navigated to. `/reconnect` and `/`
  // are skipped so the return trip is never redundant.
  const currentPath = $derived(
    $route && location.pathname + location.search + location.hash,
  );
  const reconnectHref = $derived(
    !currentPath ||
      currentPath === "/" ||
      currentPath.startsWith("/reconnect")
      ? links.reconnect()
      : links.reconnect(currentPath),
  );
  const expired = $derived(claudeAuthState.status?.expired ?? false);
  const connected = $derived(claudeAuthState.status?.connected ?? false);
  // A token that is present and unexpired but still rejected by the API with a
  // 401: the loops are parked in an auth hold. Name that state explicitly
  // rather than claiming the token "expired", which the file says it has not
  // (issue #794).
  //
  // This banner used to tell the operator that "runs are failing with 'needs
  // reconnect'". They were — but that string is acpx's session banner, printed
  // on every run, and it never meant the credential was bad (issue #801). The
  // banner accused a healthy token and sent operators to re-authenticate, which
  // could not help. An auth hold now only arms on a real 401, so the copy below
  // describes the credential, not an acpx log line.
  const rejected = $derived(
    (claudeAuthState.status?.authHold ?? false) && connected && !expired,
  );
  const heldLoops = $derived(claudeAuthState.status?.authHoldLoops ?? []);
  const daysLeft = $derived(claudeAuthState.status?.daysUntilExpiry ?? 0);

  const headline = $derived(
    expiringSoon
      ? "Claude authentication expires soon"
      : rejected
        ? "Claude authentication is being rejected"
        : expired
          ? "Claude authentication expired"
          : "Claude authentication not connected",
  );
  const linkLabel = $derived(expiringSoon ? "Reconnect now →" : "Reconnect Claude →");
</script>

{#if show}
  <div
    class="claudeauth-banner"
    class:warning={expiringSoon}
    role="status"
    aria-live="polite"
  >
    <strong>{headline}</strong>
    {#if expiringSoon}
      — the stored token expires
      {daysLeft === 0 ? "in less than a day" : daysLeft === 1 ? "tomorrow" : `in ${daysLeft} days`}.
      Reconnect at a convenient time to avoid a stalled queue.
    {:else if rejected}
      — the Claude API is rejecting the stored token with a 401, even though it
      has not expired. It was most likely revoked; reconnecting will issue a new
      one.
      {#if heldLoops.length > 0}
        Paused: {heldLoops.join(", ")}.
      {/if}
    {:else}
      — agent runs cannot reach the Claude API until you reconnect.
    {/if}
    <a class="reconnect-link" href={reconnectHref}>{linkLabel}</a>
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
  .claudeauth-banner.warning {
    background: #fff8e1;
    color: #6b4a00;
    border-bottom-color: #e6c86b;
  }
  .reconnect-link {
    margin-left: 0.5rem;
    font-weight: 600;
    color: inherit;
    white-space: nowrap;
  }
</style>
