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
  //
  // The copy is mode-aware (issue #1352). A fleet on the long-lived
  // setup-token cannot be fixed by the reconnect flow — that rewrites
  // .credentials.json, which a live CLAUDE_CODE_OAUTH_TOKEN outranks — so
  // naming "Reconnect" there would send the operator through steps that
  // provably cannot clear the hold, the same defect #1424 fixed.
  import { links, route } from "./router";
  import {
    claudeAuthState,
    needsReconnect,
    isSetupTokenMode,
    fixActionLabel,
    expiryIsEstimated,
  } from "./claudeAuth.svelte";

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
  // A token that is present and unexpired on disk but whose runs are still
  // failing to authenticate: the loops are parked in an auth hold. Name that
  // state explicitly rather than claiming the token "expired", which the file
  // says it has not (issue #794).
  //
  // This banner used to tell the operator that "runs are failing with 'needs
  // reconnect'". They were — but that string is acpx's session banner, printed
  // on every run, and it never meant the credential was bad (issue #801). The
  // banner accused a healthy token and sent operators to re-authenticate, which
  // could not help.
  //
  // It then over-corrected into diagnosing "a 401 … most likely revoked … has
  // not expired" (issue #1163). None of that is checked: errorKind
  // authentication_failed covers an expired-and-unrefreshable session too, and
  // `!expired` reflects the token currently on disk — after a reconnect a
  // different token from the one that failed. So the copy now quotes the run's
  // actual error (authHoldError) and states only what is known.
  const rejected = $derived(
    (claudeAuthState.status?.authHold ?? false) && connected && !expired,
  );
  const heldLoops = $derived(claudeAuthState.status?.authHoldLoops ?? []);
  const authHoldError = $derived(claudeAuthState.status?.authHoldError ?? "");
  const daysLeft = $derived(claudeAuthState.status?.daysUntilExpiry ?? 0);

  // How long until the stored token expires, phrased for the heads-up banner.
  // Within a day the coarse "in less than a day" was uninformative (issue
  // #991), so fall through to hours and minutes computed from `expiresAt` —
  // deliberately no seconds, which would only churn. Beyond a day the whole-day
  // wording reads better than "in 47h 12m".
  const expiryText = $derived.by(() => {
    const iso = claudeAuthState.status?.expiresAt;
    const msLeft = iso ? new Date(iso).getTime() - Date.now() : 0;
    if (iso && msLeft > 0 && msLeft < 24 * 60 * 60 * 1000) {
      return `in ${formatHoursMinutes(msLeft)}`;
    }
    return daysLeft === 0
      ? "in less than a day"
      : daysLeft === 1
        ? "tomorrow"
        : `in ${daysLeft} days`;
  });

  // formatHoursMinutes renders a sub-day duration as "5h 23m" (dropping a zero
  // hours or minutes component), or "less than a minute" when under 60s.
  function formatHoursMinutes(ms: number): string {
    const totalMinutes = Math.floor(ms / 60000);
    const hours = Math.floor(totalMinutes / 60);
    const minutes = totalMinutes % 60;
    const parts = [];
    if (hours > 0) parts.push(`${hours}h`);
    if (minutes > 0) parts.push(`${minutes}m`);
    return parts.length > 0 ? parts.join(" ") : "less than a minute";
  }

  const setupToken = $derived(isSetupTokenMode(claudeAuthState.status));
  const estimated = $derived(expiryIsEstimated(claudeAuthState.status));

  const headline = $derived(
    expiringSoon
      ? setupToken
        ? "Claude setup-token expires soon"
        : "Claude authentication expires soon"
      : rejected
        ? "Claude authentication is being rejected"
        : expired
          ? setupToken
            ? "Claude setup-token expired"
            : "Claude authentication expired"
          : "Claude authentication not connected",
  );
  const linkLabel = $derived(
    expiringSoon && !setupToken ? "Reconnect now →" : fixActionLabel(claudeAuthState.status),
  );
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
      — the stored token expires {expiryText}{estimated
        ? " (estimated — nobody recorded the real date, so it may lapse sooner)"
        : ""}.
      {#if setupToken}
        Rotate it at a convenient time to avoid a stalled queue.
      {:else}
        Reconnect at a convenient time to avoid a stalled queue.
      {/if}
    {:else if rejected}
      — {heldLoops.length > 0
        ? `runs on ${heldLoops.join(", ")} are failing to authenticate`
        : "agent runs are failing to authenticate"}.
      {#if setupToken}
        Rotating the long-lived token will replace the credential they are
        failing on.
      {:else}
        Reconnecting will issue a fresh token.
      {/if}
      {#if authHoldError}
        Last error: <code>{authHoldError}</code>.
      {/if}
    {:else if setupToken}
      — agent runs cannot reach the Claude API until the long-lived token is
      rotated.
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
  .claudeauth-banner code {
    font-size: 0.85em;
    padding: 0 0.2em;
    border-radius: 3px;
    background: rgba(0, 0, 0, 0.06);
    word-break: break-word;
  }
</style>
