<script lang="ts">
  // Self-service "Reconnect Claude" page. Drives the daemon-side
  // `claude auth login` flow (internal/webui/claudeauth.go): start it to get
  // the Anthropic sign-in URL, open it, paste the returned authorization code
  // back here. On success the daemon's credentials file is refreshed and agent
  // runs authenticate again — no shell access to the daemon needed.
  import { onMount, onDestroy } from "svelte";
  import { api, ApiError, type ClaudeAuthStatus } from "../lib/api/client";
  import {
    claudeAuthState,
    refreshClaudeAuth,
    needsReconnect,
    isSetupTokenMode,
    expiryIsEstimated,
  } from "../lib/claudeAuth.svelte";
  import { links, navigate } from "../lib/router";
  import { createVerifyClock } from "../lib/verifyClock.svelte";
  import ClaudeSetupToken from "../lib/ClaudeSetupToken.svelte";
  import GeminiReconnect from "../lib/GeminiReconnect.svelte";

  type Phase = "idle" | "starting" | "code" | "submitting" | "done";

  // redirectDelayMs keeps the "Reconnected." confirmation on screen just long
  // enough for the user to register that the flow succeeded before the SPA
  // pushes them back to where they came from (where the banner is already
  // gone).
  const redirectDelayMs = 1500;

  let phase = $state<Phase>("idle");
  let url = $state("");
  let code = $state("");
  let error = $state("");
  let result = $state<ClaudeAuthStatus | null>(null);
  let redirectTimer: ReturnType<typeof setTimeout> | undefined;

  const status = $derived(claudeAuthState.status);
  // In setup-token mode the credential in use is the long-lived token, not the
  // session this flow writes — and the token outranks it. Saying so is the
  // point: without it an operator would complete the reconnect, see the fleet
  // stay parked, and have nothing explaining why (issue #1352).
  const setupToken = $derived(isSetupTokenMode(status));
  const estimated = $derived(expiryIsEstimated(status));

  // `?return=/loops/foo` sends the user back to the page they clicked the
  // banner from (issue #891) instead of dumping them on the dashboard. Only
  // same-origin absolute paths are honoured — anything else (missing, an
  // off-site URL, a protocol-relative `//evil.example`) falls back to the
  // dashboard so a doctored link cannot bounce the user off the app.
  const returnTo = safeReturnPath(
    new URLSearchParams(location.search).get("return"),
  );
  const returnLabel = returnTo ? "previous page" : "dashboard";

  function safeReturnPath(raw: string | null): string | null {
    if (!raw) return null;
    if (!raw.startsWith("/")) return null;
    if (raw.startsWith("//") || raw.startsWith("/\\")) return null;
    return raw;
  }

  onMount(() => {
    refreshClaudeAuth();
  });

  const verify = createVerifyClock();

  onDestroy(() => {
    if (redirectTimer !== undefined) clearTimeout(redirectTimer);
    verify.stop();
  });

  function goBack() {
    if (redirectTimer !== undefined) {
      clearTimeout(redirectTimer);
      redirectTimer = undefined;
    }
    navigate(returnTo ?? links.dashboard());
  }

  function fmtExpiry(s: ClaudeAuthStatus | null): string {
    if (!s?.expiresAt) return "unknown";
    const d = new Date(s.expiresAt);
    if (isNaN(d.getTime())) return s.expiresAt;
    return d.toLocaleString();
  }

  async function start() {
    error = "";
    phase = "starting";
    try {
      const r = await api.startClaudeAuth();
      url = r.url;
      phase = "code";
    } catch (e) {
      error = e instanceof ApiError ? e.message : String(e);
      phase = "idle";
    }
  }

  async function submit() {
    // One submit per flow: the daemon feeds a single pty, and a second code
    // racing the first interleaves the two into one corrupt code. The button is
    // disabled while verifying, but the field's Enter handler is not.
    if (phase === "submitting") return;
    if (!code.trim()) return;
    error = "";
    phase = "submitting";
    verify.start();
    try {
      result = await api.submitClaudeAuthCode(code.trim());
      code = "";
      await refreshClaudeAuth();
      phase = "done";
      // Auto-redirect once the token is refreshed — the user came here from
      // the "Reconnect Claude" banner, and the banner is gone now, so there
      // is nothing further to do on this page. When a `return` query param
      // was passed the SPA sends them back to the page they were on; without
      // one it falls back to the dashboard.
      redirectTimer = setTimeout(goBack, redirectDelayMs);
    } catch (e) {
      error = e instanceof ApiError ? e.message : String(e);
      phase = "code";
    } finally {
      verify.stop();
    }
  }

  function reset() {
    if (redirectTimer !== undefined) {
      clearTimeout(redirectTimer);
      redirectTimer = undefined;
    }
    phase = "idle";
    url = "";
    code = "";
    error = "";
    result = null;
    refreshClaudeAuth();
  }
</script>

<div class="reconnect">
  <h1>Reconnect Claude</h1>

  <p class="intro">
    Agent runs authenticate with a Claude subscription token stored on the
    daemon. When it expires, runs fail with <code>authentication_failed</code>.
    This flow refreshes it by running <code>claude auth login</code> and
    handing you the Anthropic sign-in link.
  </p>

  <section class="statuscard" class:bad={needsReconnect(status)}>
    {#if !claudeAuthState.loaded}
      <span class="muted">Checking current status…</span>
    {:else if setupToken}
      {#if status?.expired}
        <strong>Long-lived token expired.</strong> Expired {fmtExpiry(status)}.
      {:else}
        <strong class="ok">Connected via the long-lived token.</strong>
        {#if status?.account}{status.account}{/if}
        <span class="muted">valid until {fmtExpiry(status)}</span>
        {#if estimated}<span class="badge">estimated</span>{/if}
      {/if}
      <p class="modenote">
        This page's flow writes the subscription session, which the long-lived
        token takes precedence over — so completing it will not change how runs
        authenticate while the token is in use. Manage the token in the
        <strong>Long-lived token</strong> card below.
      </p>
    {:else if !status?.connected}
      <strong>Not connected.</strong> No Claude credentials on the daemon.
    {:else if status.expired}
      <strong>Token expired.</strong> Expired {fmtExpiry(status)}.
      {#if status.account}<span class="muted">({status.account})</span>{/if}
    {:else}
      <strong class="ok">Connected.</strong>
      {#if status.account}{status.account}{/if}
      {#if status.subscriptionType}<span class="badge">{status.subscriptionType}</span>{/if}
      <span class="muted">valid until {fmtExpiry(status)}</span>
    {/if}
  </section>

  {#if error}
    <div class="error" role="alert">{error}</div>
  {/if}

  {#if phase === "idle" || phase === "starting"}
    <button class="primary" onclick={start} disabled={phase === "starting"}>
      {phase === "starting" ? "Starting…" : "Start reconnect"}
    </button>
  {:else if phase === "code" || phase === "submitting"}
    <ol class="steps">
      <li>
        Open the sign-in link and authorize (a Claude subscription is required):
        <div class="urlbox">
          <a href={url} target="_blank" rel="noopener noreferrer">{url}</a>
        </div>
      </li>
      <li>
        Copy the authorization code Anthropic shows you and paste it here:
        <div class="codebox">
          <input
            type="text"
            bind:value={code}
            placeholder="Paste authorization code"
            autocomplete="off"
            spellcheck="false"
            onkeydown={(e) => e.key === "Enter" && submit()}
            disabled={phase === "submitting"}
          />
          <button
            class="primary"
            onclick={submit}
            disabled={phase === "submitting" || !code.trim()}
          >
            {phase === "submitting" ? verify.label : "Submit code"}
          </button>
        </div>
      </li>
    </ol>
    <button class="link" onclick={reset}>Cancel</button>
  {:else if phase === "done"}
    <div class="success" role="status">
      <strong>Reconnected.</strong>
      {#if result?.account}Signed in as {result.account}.{/if}
      Token valid until {fmtExpiry(result)}. New agent runs will authenticate.
      Returning to the {returnLabel}…
    </div>
    <button class="primary" onclick={goBack}>
      {returnTo ? "Go back" : "Go to dashboard"}
    </button>
  {/if}

  <ClaudeSetupToken />
  <GeminiReconnect />
</div>

<style>
  /* Uses the app's dark theme variables (app.css) so text/links stay high
     contrast — the earlier hardcoded light palette was unreadable on the dark
     background and made links light-blue-on-light-grey. */
  .reconnect {
    max-width: 720px;
    margin: 1.5rem auto;
    padding: 0 1rem;
    color: var(--fg);
  }
  .intro {
    color: var(--muted);
    line-height: 1.5;
  }
  .intro code,
  code {
    background: var(--panel-2);
    border-radius: 4px;
    padding: 0.05rem 0.3rem;
    font-size: 0.85em;
  }
  .statuscard {
    border: 1px solid var(--border);
    border-radius: var(--radius);
    padding: 0.75rem 1rem;
    margin: 1rem 0;
    background: var(--panel);
  }
  .statuscard.bad {
    border-color: var(--red);
    background: rgba(248, 81, 73, 0.12);
  }
  .modenote {
    color: var(--muted);
    font-size: 0.85rem;
    line-height: 1.5;
    margin: 0.5rem 0 0;
  }
  .ok {
    color: var(--green);
  }
  .steps {
    line-height: 1.6;
    padding-left: 1.25rem;
  }
  .urlbox {
    margin: 0.4rem 0 0.8rem;
    padding: 0.5rem;
    background: var(--panel-2);
    border: 1px solid var(--border);
    border-radius: 4px;
    word-break: break-all;
    font-size: 0.85rem;
  }
  .urlbox a {
    color: var(--accent);
  }
  .codebox {
    display: flex;
    gap: 0.5rem;
    margin-top: 0.4rem;
    flex-wrap: wrap;
  }
  .codebox input {
    flex: 1 1 260px;
    padding: 0.4rem 0.5rem;
    font-family: monospace;
    background: var(--panel-2);
    color: var(--fg);
    border: 1px solid var(--border);
    border-radius: 4px;
  }
  .error {
    background: rgba(248, 81, 73, 0.15);
    color: var(--red);
    border: 1px solid var(--red);
    border-radius: 4px;
    padding: 0.5rem 0.75rem;
    margin: 0.75rem 0;
    white-space: pre-wrap;
  }
  .success {
    background: rgba(63, 185, 80, 0.15);
    color: var(--green);
    border: 1px solid var(--green);
    border-radius: 4px;
    padding: 0.5rem 0.75rem;
    margin: 0.75rem 0;
  }
  .badge {
    display: inline-block;
    background: rgba(79, 140, 255, 0.18);
    color: var(--accent);
    border-radius: 999px;
    padding: 0.1rem 0.5rem;
    font-size: 0.78rem;
    font-weight: 600;
    margin: 0 0.25rem;
  }
  .muted {
    color: var(--muted);
  }
  button.link {
    background: none;
    border: none;
    color: var(--accent);
    cursor: pointer;
    padding: 0;
    margin-top: 0.5rem;
  }
</style>
