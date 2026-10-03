<script lang="ts">
  // "Long-lived token" card: the EXPERIMENTAL alternative to the reconnect flow
  // above it (internal/webui/claudesetuptoken.go, issue #1352).
  //
  // `claude setup-token` mints an sk-ant-oat01… token that is valid for a year
  // and that Claude Code reads from CLAUDE_CODE_OAUTH_TOKEN, outranking the
  // subscription session in .credentials.json. That turns "reconnect whenever
  // the session lapses" into one rotation a year.
  //
  // Minting needs a browser and a one-time consent, which no amount of code
  // removes — but the card offers both ways through it. Minting on the daemon
  // (claudesetuptokenmint.go) drives the CLI under a pty and keeps the token out
  // of the operator's hands entirely, and is the only way to get a sourced
  // rather than estimated expiry; pasting a token minted elsewhere
  // (claudesetuptoken.go) always works, including where the daemon cannot run
  // the CLI. The mint button is listed first for that reason.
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

  // "minting"/"code"/"submitting" are the daemon-driven mint flow (start →
  // authorize URL → pasted code); "saving" is the paste field. They share
  // `phase` because only one of them can be in flight: the daemon runs a single
  // pty session and writes a single fleet credential.
  type Phase =
    | "idle"
    | "minting"
    | "code"
    | "submitting"
    | "saving"
    | "done";

  let phase = $state<Phase>("idle");
  let token = $state("");
  let expiresAt = $state("");
  let url = $state("");
  let code = $state("");
  let error = $state("");

  const status = $derived(claudeAuthState.status);
  const active = $derived(isSetupTokenMode(status));
  const estimated = $derived(expiryIsEstimated(status));
  const enabled = $derived(status?.setupTokenEnabled ?? false);

  // The alert sits at the top of a card that is taller than a phone screen,
  // while both submit buttons are at the bottom. A rejected paste therefore
  // rendered its error where the operator could not see it, and the only
  // visible effect of pressing the button was the field emptying — reported,
  // accurately, as "nothing happens" (#1449). Bring the alert to the operator.
  let errorEl: HTMLDivElement | undefined = $state();
  // Bumped on every failure. Without it a repeated *identical* message is a
  // no-op for $state (primitives are !==-gated), the effect does not re-run,
  // and pressing the button a second time reproduces the very symptom this
  // card is being fixed for.
  let errorSeq = $state(0);
  $effect(() => {
    errorSeq;
    if (!error || !errorEl) return;
    errorEl.scrollIntoView({ block: "center", behavior: "smooth" });
  });

  // The one way to set `error`, so neither the counter nor the scroll can be
  // forgotten at a new call site.
  function fail(e: unknown) {
    error = e instanceof ApiError ? e.message : String(e);
    errorSeq += 1;
  }

  function fmtDate(iso: string | undefined): string {
    if (!iso) return "unknown";
    const d = new Date(iso);
    return isNaN(d.getTime()) ? iso : d.toLocaleDateString();
  }

  async function save() {
    if (!token.trim()) {
      fail("Paste the token `claude setup-token` printed (sk-ant-oat01…) first.");
      return;
    }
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
      // Keep the pasted token on failure. The common rejections are a mistyped
      // expiry or a clipboard that wrapped the token across lines, and wiping
      // the field cost a re-paste on the device least able to afford one — on
      // top of hiding that anything had happened at all (#1449). It is still
      // cleared on success, on Remove and on Cancel.
      fail(e);
      phase = "idle";
    }
  }

  // mint() asks the daemon to run `claude setup-token` itself. Preferred over
  // pasting when it works: the CLI prints the token's real validity, so the
  // stored expiry is sourced instead of an estimate — and an estimate that runs
  // long is the one case where a dead fleet gets no heads-up at all.
  async function mint() {
    error = "";
    phase = "minting";
    try {
      url = (await api.startClaudeSetupTokenMint()).url;
      phase = "code";
    } catch (e) {
      fail(e);
      phase = "idle";
    }
  }

  // How long the daemon will hold the submit open (claudeAuthCodeTimeout in
  // internal/webui/claudeauth.go). Shown, and counted against, because a bare
  // "Verifying…" reads as hung after ten seconds -- the operator cannot tell a
  // CLI exchanging the code from one that will never answer.
  const verifyBudgetSeconds = 90;
  let verifySeconds = $state(0);
  let verifyTimer: ReturnType<typeof setInterval> | undefined;

  function startVerifyClock() {
    verifySeconds = 0;
    clearInterval(verifyTimer);
    verifyTimer = setInterval(() => (verifySeconds += 1), 1000);
  }

  function stopVerifyClock() {
    clearInterval(verifyTimer);
    verifyTimer = undefined;
  }

  async function submitCode() {
    if (!code.trim()) {
      fail("Paste the authorization code from the sign-in page first.");
      return;
    }
    error = "";
    phase = "submitting";
    startVerifyClock();
    try {
      await api.submitClaudeSetupTokenMintCode(code.trim());
      code = "";
      url = "";
      await refreshClaudeAuth();
      phase = "done";
    } catch (e) {
      fail(e);
      phase = "code";
    } finally {
      stopVerifyClock();
    }
  }

  async function remove() {
    error = "";
    // The paste field and this button render together while a token is active,
    // so a rejected paste (which now keeps its value, deliberately) could sit
    // in component state for the life of the tab. Clear it here too.
    token = "";
    expiresAt = "";
    try {
      await api.removeClaudeSetupToken();
      await refreshClaudeAuth();
      phase = "idle";
    } catch (e) {
      fail(e);
    }
  }

  function reset() {
    phase = "idle";
    token = "";
    expiresAt = "";
    url = "";
    code = "";
    error = "";
    refreshClaudeAuth();
  }
</script>

{#if enabled}
  <div class="setuptoken">
    <h2>Long-lived token <span class="badge warn">experimental</span></h2>

    <p class="intro">
      Instead of the subscription session above, the fleet can authenticate with
      a one-year token from <code>claude setup-token</code>. It takes precedence
      over the session above, so the whole fleet switches to it immediately and
      needs one rotation a year instead of a reconnect whenever the session
      lapses. <strong>Not the recommended path yet</strong> — the reconnect flow
      above stays the default.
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
        warning. Mint a replacement below and the date comes from the CLI
        instead, or paste one with the expiry Anthropic showed you.
      </p>
    {/if}

    {#if error}
      <div class="error" role="alert" bind:this={errorEl}>{error}</div>
    {/if}

    {#if phase === "done"}
      <div class="success" role="status">
        <strong>Stored.</strong> New agent runs authenticate with the long-lived
        token.
      </div>
      <button class="link" onclick={reset}>Replace it</button>
      <button class="link danger" onclick={remove}>Remove</button>
    {:else if phase === "code" || phase === "submitting"}
      <ol class="steps">
        <li>
          Open the sign-in link and authorize (a Claude subscription is
          required):
          <div class="urlbox">
            <a href={url} target="_blank" rel="noopener noreferrer">{url}</a>
          </div>
        </li>
        <li>
          Copy the authorization code Anthropic shows you and paste it here. The
          daemon stores the minted token directly — it is never shown, here or
          anywhere else. Submitting types the code into the CLI and waits for it
          to exchange it, which can take up to {verifyBudgetSeconds} seconds —
          leave this page open, and don't start a second attempt, which would
          kill this one.
          <div class="codebox">
            <input
              type="text"
              bind:value={code}
              placeholder="Paste authorization code"
              autocomplete="off"
              spellcheck="false"
              onkeydown={(e) => e.key === "Enter" && submitCode()}
            />
            <button
              class="primary"
              onclick={submitCode}
              disabled={phase === "submitting" || !code.trim()}
            >
              {phase === "submitting"
                ? `Verifying… ${verifySeconds}s of up to ${verifyBudgetSeconds}s`
                : "Submit code"}
            </button>
          </div>
        </li>
      </ol>
      <button class="link" onclick={reset}>Cancel</button>
    {:else}
      <h3>Mint one on the daemon</h3>
      <p class="intro small">
        The daemon runs <code>claude setup-token</code> for you and hands you the
        Anthropic sign-in link. Preferred when it works: the token is never
        displayed, so it does not pass through a clipboard, and where the CLI
        reports the token's validity the expiry recorded here is sourced rather
        than estimated.
      </p>
      <button
        class="primary"
        onclick={mint}
        disabled={phase === "minting"}
      >
        {phase === "minting"
          ? "Starting…"
          : active
            ? "Mint a replacement"
            : "Mint a token"}
      </button>

      <h3>Or paste one you minted elsewhere</h3>
      <p class="intro small">
        Run <code>claude setup-token</code> on a machine with a browser and a
        Claude subscription, then paste the <code>sk-ant-oat01…</code> token it
        prints. This always works, even where the daemon cannot drive the CLI.
      </p>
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
  h3 {
    font-size: 0.95rem;
    margin: 1.5rem 0 0.25rem;
  }
  /* Mirrors Reconnect.svelte's two-step layout; styles are scoped per
     component, so the shared look has to be restated rather than inherited. */
  .steps {
    line-height: 1.6;
    padding-left: 1.25rem;
    color: var(--muted);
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
