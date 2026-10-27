<script lang="ts">
  // Global forge-token banner (issue #973). It covers two different tokens,
  // because they fail independently:
  //
  // - The shared token (GITHUB_TOKEN) the daemon runs every loop with. When it
  //   expires or is revoked every loop 401s at once. Red once calls come back
  //   401, yellow while it is still valid but within a week of expiry. The
  //   operator rotates it out of band, so this part is informational.
  // - The caller's own connected PAT, which Web UI actions (comments, labels,
  //   new issues) run as. It can be revoked or expire while the shared token is
  //   fine; then every action fails with a raw "401 Bad credentials". Red when
  //   rejected or expired, yellow within a week of expiry, with a reconnect
  //   button that opens the connect dialog.
  //
  // Same shape as ClaudeAuthBanner (auth holds) and AgentQuotaBanner (quota
  // cooldowns).
  import { onMount } from "svelte";
  import { forgeAuthState, refreshForgeAuth } from "./forgeAuth.svelte";

  onMount(() => {
    // Refresh periodically so the banner appears when a token starts 401ing
    // (or nears expiry) and clears once it recovers, without a page reload. The
    // 30s cadence matches AgentQuotaBanner.
    const refreshID = window.setInterval(() => {
      void refreshForgeAuth();
    }, 30_000);
    return () => window.clearInterval(refreshID);
  });

  const status = $derived(forgeAuthState.status);

  // --- shared token ---
  const unauthorized = $derived(!!status?.unauthorized);
  // Only warn about an approaching expiry when the token is not already 401ing:
  // the action-required banner takes precedence.
  const expiringSoon = $derived(
    !unauthorized && (status?.expiringSoon ?? false),
  );
  const showShared = $derived(unauthorized || expiringSoon);
  const loops = $derived(status?.unauthorizedLoops ?? []);
  const sharedName = $derived(
    (status?.tokenSources ?? []).length > 0
      ? `shared bot token (${(status?.tokenSources ?? []).join(", ")})`
      : "shared bot token",
  );

  // --- caller's personal token ---
  const personal = $derived(status?.personal);
  const personalBroken = $derived(
    !!personal && (personal.rejected || personal.expired),
  );
  const personalSoon = $derived(
    !!personal && !personalBroken && personal.expiringSoon,
  );
  const showPersonal = $derived(personalBroken || personalSoon);

  // when renders an absolute UTC timestamp plus a relative day count, e.g.
  // "on 2026-10-31 20:13 UTC (in 4 days)", so "soon" is never the only cue.
  function when(iso: string | undefined, days: number | undefined): string {
    if (!iso) return "soon";
    const at = `${iso.slice(0, 10)} ${iso.slice(11, 16)} UTC`;
    const d = days ?? 0;
    // d is rounded down, so 1 means 24–48h: "in 1 day", not "tomorrow".
    const rel =
      d === 0 ? "in less than a day" : d === 1 ? "in 1 day" : `in ${d} days`;
    return `on ${at} (${rel})`;
  }

  function stamp(iso: string | undefined): string {
    if (!iso) return "";
    return ` at ${iso.slice(0, 10)} ${iso.slice(11, 16)} UTC`;
  }

  function reconnect() {
    window.dispatchEvent(new Event("open-forge-connect"));
  }
</script>

{#if showPersonal && personal}
  <div
    class="forgeauth-banner"
    class:warning={personalSoon}
    role="status"
    aria-live="polite"
  >
    {#if personal.rejected}
      <strong>Your {personal.domain} token was rejected</strong>
      — {personal.domain} rejected the token connected as
      <code>{personal.login}</code>{stamp(personal.rejectedAt)}. It was
      revoked, regenerated or has expired. Comments, label changes and new
      issues from this dashboard fail until you reconnect it.
      {#if !unauthorized}
        The loops are not affected; they run with the {sharedName}.
      {/if}
    {:else if personal.expired}
      <strong>Your {personal.domain} token has expired</strong>
      — the token connected as <code>{personal.login}</code> expired{stamp(
        personal.expiresAt,
      )}. Comments, label changes and new issues from this dashboard fail until
      you reconnect it.
    {:else}
      <strong>Your {personal.domain} token expires soon</strong>
      — the token connected as <code>{personal.login}</code> expires
      {when(personal.expiresAt, personal.daysUntilExpiry)}. Reconnect with a
      fresh one so dashboard actions keep working.
    {/if}
    <button type="button" onclick={reconnect}>Reconnect</button>
  </div>
{/if}

{#if showShared}
  <div
    class="forgeauth-banner"
    class:warning={expiringSoon}
    role="status"
    aria-live="polite"
  >
    {#if expiringSoon}
      <strong>Shared bot token expires soon</strong>
      — the {sharedName} that every loop runs with expires
      {when(status?.expiresAt, status?.daysUntilExpiry)}. Rotate it before then
      to avoid a fleet-wide stall. Your own connected token is separate.
    {:else}
      <strong>Shared bot token unauthorized</strong>
      — the forge is rejecting the {sharedName} with a 401; it is invalid,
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
  .forgeauth-banner button {
    margin-left: 0.5rem;
  }
</style>
