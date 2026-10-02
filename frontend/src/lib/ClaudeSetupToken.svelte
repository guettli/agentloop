<script lang="ts">
  // "Long-lived token" card: the EXPERIMENTAL alternative to the reconnect flow
  // above it (internal/webui/claudesetuptoken.go, issue #1352).
  //
  // `claude setup-token` mints an sk-ant-oat01… token that is valid for a year
  // and that Claude Code reads from CLAUDE_CODE_OAUTH_TOKEN, outranking the
  // subscription session in .credentials.json. Minting it needs a browser and a
  // one-time consent, so the operator runs the command wherever they have one
  // and pastes the result here — the daemon cannot do it for them. That turns
  // "reconnect whenever the session lapses" into one rotation a year.
  //
  // The card renders only when the daemon opted in
  // (status.setupTokenEnabled); the endpoints 404 otherwise. It is deliberately
  // not presented as the recommended path: the reconnect flow above remains the
  // default while the subscription-terms question is open.
  import { api, ApiError } from "./api/client";
  import {
    claudeAuthState,
    refreshClaudeAuth,
    isSetupTokenMode,
    expiryIsEstimated,
  } from "./claudeAuth.svelte";

  type Phase = "idle" | "saving" | "done";

  let phase = $state<Phase>("idle");
  let token = $state("");
  let expiresAt = $state("");
  let error = $state("");

  const status = $derived(claudeAuthState.status);
  const active = $derived(isSetupTokenMode(status));
  const estimated = $derived(expiryIsEstimated(status));
  const enabled = $derived(status?.setupTokenEnabled ?? false);

  function fmtDate(iso: string | undefined): string {
    if (!iso) return "unknown";
    const d = new Date(iso);
    return isNaN(d.getTime()) ? iso : d.toLocaleDateString();
  }

  async function save() {
    if (!token.trim()) return;
    error = "";
    phase = "saving";
    try {
      await api.setClaudeSetupToken(token.trim(), expiresAt.trim());
      // Clear the pasted secret from component state as soon as it is stored,
      // so it is not sitting in the tab for the rest of the session.
      token = "";
      expiresAt = "";
      await refreshClaudeAuth();
      phase = "done";
    } catch (e) {
      token = "";
      error = e instanceof ApiError ? e.message : String(e);
      phase = "idle";
    }
  }

  async function remove() {
    error = "";
    try {
      await api.removeClaudeSetupToken();
      await refreshClaudeAuth();
      phase = "idle";
    } catch (e) {
      error = e instanceof ApiError ? e.message : String(e);
    }
  }

  function reset() {
    phase = "idle";
    token = "";
    expiresAt = "";
    error = "";
    refreshClaudeAuth();
  }
</script>

{#if enabled}
  <div class="setuptoken">
    <h2>Long-lived token <span class="badge warn">experimental</span></h2>

    <p class="intro">
      Instead of the subscription session above, the fleet can authenticate with
      a one-year token from <code>claude setup-token</code>. Run that command on
      a machine with a browser and a Claude subscription, then paste the
      <code>sk-ant-oat01…</code> token it prints. It takes precedence over the
      session above, so the whole fleet switches to it immediately and needs one
      rotation a year instead of a reconnect whenever the session lapses.
      <strong>Not the recommended path yet</strong> — the reconnect flow above
      stays the default.
    </p>

    <section class="statuscard" class:good={active}>
      {#if !claudeAuthState.loaded}
        <span class="muted">Checking current status…</span>
      {:else if active}
        <strong class="ok">Active.</strong> The fleet authenticates with the
        long-lived token.
        <span class="muted">
          Stored {fmtDate(status?.mintedAt)}, expires {fmtDate(status?.expiresAt)}
        </span>
        {#if estimated}
          <span class="badge warn">estimated expiry</span>
        {/if}
      {:else}
        <strong>Not in use.</strong> The fleet authenticates with the
        subscription session above.
      {/if}
    </section>

    {#if estimated && active}
      <p class="intro small">
        Nobody recorded this token's real expiry, so the date shown is a guess
        from the one-year lifetime — the token may lapse earlier with no
        warning. Replace it below with the expiry Anthropic showed you to fix
        the date.
      </p>
    {/if}

    {#if error}
      <div class="error" role="alert">{error}</div>
    {/if}

    {#if phase === "done"}
      <div class="success" role="status">
        <strong>Stored.</strong> New agent runs authenticate with the long-lived
        token.
      </div>
      <button class="link" onclick={reset}>Replace it</button>
      <button class="link danger" onclick={remove}>Remove</button>
    {:else}
      <div class="codebox">
        <input
          type="password"
          bind:value={token}
          placeholder="Paste setup-token (sk-ant-oat01…)"
          autocomplete="off"
          spellcheck="false"
          onkeydown={(e) => e.key === "Enter" && save()}
        />
        <input
          class="expiry"
          type="text"
          bind:value={expiresAt}
          placeholder="Expiry (YYYY-MM-DD, optional)"
          autocomplete="off"
          spellcheck="false"
          onkeydown={(e) => e.key === "Enter" && save()}
        />
        <button
          class="primary"
          onclick={save}
          disabled={phase === "saving" || !token.trim()}
        >
          {phase === "saving" ? "Storing…" : active ? "Replace token" : "Store token"}
        </button>
      </div>
      <p class="intro small">
        Leave the expiry blank to record the estimated one-year date. Entering
        the date Anthropic showed you is better: an estimate that runs long is
        the one case where a dead fleet gets no heads-up at all.
      </p>
      {#if active}
        <button class="link danger" onclick={remove}>
          Remove token (revert to the subscription session)
        </button>
      {/if}
    {/if}
  </div>
{/if}

<style>
  /* Mirrors GeminiReconnect.svelte / Reconnect.svelte (app.css variables). */
  .setuptoken {
    margin-top: 2.5rem;
    padding-top: 1.5rem;
    border-top: 1px solid var(--border);
    color: var(--fg);
  }
  .intro {
    color: var(--muted);
    line-height: 1.5;
  }
  .intro.small {
    font-size: 0.85rem;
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
  .statuscard.good {
    border-color: var(--green);
    background: rgba(63, 185, 80, 0.1);
  }
  .ok {
    color: var(--green);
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
  .codebox input.expiry {
    flex: 0 1 190px;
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
    border-radius: 999px;
    padding: 0.1rem 0.5rem;
    font-size: 0.78rem;
    font-weight: 600;
    margin: 0 0.25rem;
    background: rgba(79, 140, 255, 0.18);
    color: var(--accent);
  }
  .badge.warn {
    background: rgba(230, 200, 107, 0.18);
    color: #e6c86b;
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
  button.link.danger {
    color: var(--red);
    margin-left: 1rem;
  }
</style>
