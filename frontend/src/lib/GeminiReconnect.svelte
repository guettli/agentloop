<script lang="ts">
  // Self-service "Reconnect Gemini" card. Two ways to connect:
  //
  //  1. Connect with Google (recommended) — uses your Gemini/Google AI Pro
  //     subscription. We run gemini-cli's own OAuth: you open a Google sign-in
  //     URL, and because gemini's redirect is loopback (it can't reach the
  //     daemon), you paste the URL your browser lands on back here once. The
  //     daemon exchanges it and writes ~/.gemini/oauth_creds.json, which rides
  //     the credential sync to workers and refreshes in place.
  //  2. API key — a Google AI Studio key (bills on the API tier, not your
  //     subscription). Stored as GEMINI_API_KEY in ~/.gemini/.env.
  //
  // Rendered on the Reconnect page beneath the Claude flow.
  import { onMount } from "svelte";
  import { api, ApiError, type GeminiAuthStatus } from "./api/client";
  import { geminiAuthState, refreshGeminiAuth } from "./geminiAuth.svelte";

  type Phase =
    | "idle"
    | "oauthStarting"
    | "oauthPaste"
    | "oauthFinishing"
    | "savingKey"
    | "done";

  let phase = $state<Phase>("idle");
  let authUrl = $state("");
  let pastedUrl = $state("");
  let apiKey = $state("");
  let error = $state("");
  let result = $state<GeminiAuthStatus | null>(null);
  let showKeyPath = $state(false);

  const status = $derived(geminiAuthState.status);

  onMount(() => {
    refreshGeminiAuth();
  });

  async function connectGoogle() {
    error = "";
    phase = "oauthStarting";
    try {
      authUrl = (await api.startGeminiOAuth()).url;
      pastedUrl = "";
      phase = "oauthPaste";
    } catch (e) {
      error = e instanceof ApiError ? e.message : String(e);
      phase = "idle";
    }
  }

  async function finishGoogle() {
    if (!pastedUrl.trim()) return;
    error = "";
    phase = "oauthFinishing";
    try {
      result = await api.completeGeminiOAuth(pastedUrl.trim());
      pastedUrl = "";
      await refreshGeminiAuth();
      phase = "done";
    } catch (e) {
      error = e instanceof ApiError ? e.message : String(e);
      phase = "oauthPaste";
    }
  }

  async function saveKey() {
    if (!apiKey.trim()) return;
    error = "";
    phase = "savingKey";
    try {
      result = await api.setGeminiAuthKey(apiKey.trim());
      apiKey = "";
      await refreshGeminiAuth();
      phase = "done";
    } catch (e) {
      error = e instanceof ApiError ? e.message : String(e);
      phase = "idle";
    }
  }

  async function disconnect() {
    error = "";
    try {
      await api.disconnectGeminiAuth();
      await refreshGeminiAuth();
      result = null;
      phase = "idle";
    } catch (e) {
      error = e instanceof ApiError ? e.message : String(e);
    }
  }

  function reset() {
    phase = "idle";
    authUrl = "";
    pastedUrl = "";
    apiKey = "";
    error = "";
    result = null;
    refreshGeminiAuth();
  }
</script>

<div class="gemini">
  <h2>Reconnect Gemini</h2>

  <p class="intro">
    Runs on the <code>gemini</code> agent authenticate with Google. The
    recommended path uses your Gemini/Google AI Pro subscription via a one-time
    Google sign-in.
  </p>

  <section class="statuscard" class:bad={geminiAuthState.loaded && !status?.connected}>
    {#if !geminiAuthState.loaded}
      <span class="muted">Checking current status…</span>
    {:else if !status?.connected}
      <strong>Not connected.</strong> No Gemini credentials on the daemon.
    {:else if status.oauth}
      <strong class="ok">Connected.</strong>
      <span class="muted">Signed in with Google (subscription)</span>
    {:else}
      <strong class="ok">Connected.</strong>
      <span class="muted">API key</span>
      {#if status.keyHint}<span class="badge">{status.keyHint}</span>{/if}
    {/if}
  </section>

  {#if error}
    <div class="error" role="alert">{error}</div>
  {/if}

  {#if phase === "done"}
    <div class="success" role="status">
      <strong>Connected.</strong>
      {#if result?.oauth}
        Signed in with Google — new gemini runs will use your subscription.
      {:else if result?.validated}
        API key verified — new gemini runs will authenticate.
      {:else}
        {result?.detail ?? "Saved."} New gemini runs will use it.
      {/if}
    </div>
    <button class="link" onclick={reset}>Reconnect / change method</button>
  {:else if phase === "oauthPaste" || phase === "oauthFinishing"}
    <ol class="steps">
      <li>
        Open the Google sign-in link and approve with the account that holds
        your subscription:
        <div class="urlbox">
          <a href={authUrl} target="_blank" rel="noopener noreferrer">{authUrl}</a>
        </div>
      </li>
      <li>
        Your browser will land on a <code>localhost</code> page that won't load
        — that's expected. Copy that page's full URL from the address bar and
        paste it here:
        <div class="codebox">
          <input
            type="text"
            bind:value={pastedUrl}
            placeholder="http://localhost:8976/oauth2callback?code=…&state=…"
            autocomplete="off"
            spellcheck="false"
            onkeydown={(e) => e.key === "Enter" && finishGoogle()}
          />
          <button
            class="primary"
            onclick={finishGoogle}
            disabled={phase === "oauthFinishing" || !pastedUrl.trim()}
          >
            {phase === "oauthFinishing" ? "Finishing…" : "Finish sign-in"}
          </button>
        </div>
      </li>
    </ol>
    <button class="link" onclick={reset}>Cancel</button>
  {:else}
    <!-- idle / starting -->
    <button
      class="primary"
      onclick={connectGoogle}
      disabled={phase === "oauthStarting"}
    >
      {phase === "oauthStarting" ? "Starting…" : "Connect with Google"}
    </button>

    {#if status?.connected}
      <button class="link danger" onclick={disconnect}>Disconnect</button>
    {/if}

    <div class="keypath">
      <button class="link" onclick={() => (showKeyPath = !showKeyPath)}>
        {showKeyPath ? "▾" : "▸"} Use a Google AI Studio API key instead
      </button>
      {#if showKeyPath}
        <p class="intro small">
          An API key from
          <a
            href="https://aistudio.google.com/app/apikey"
            target="_blank"
            rel="noopener noreferrer">Google AI Studio</a
          >
          bills on the API tier (its own quota), <em>not</em> your subscription.
        </p>
        <div class="codebox">
          <input
            type="password"
            bind:value={apiKey}
            placeholder="Paste Gemini API key (AIza…)"
            autocomplete="off"
            spellcheck="false"
            onkeydown={(e) => e.key === "Enter" && saveKey()}
          />
          <button
            class="primary"
            onclick={saveKey}
            disabled={phase === "savingKey" || !apiKey.trim()}
          >
            {phase === "savingKey" ? "Verifying…" : "Save key"}
          </button>
        </div>
      {/if}
    </div>
  {/if}
</div>

<style>
  /* Mirrors Reconnect.svelte's dark-theme styling (app.css variables). */
  .gemini {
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
    margin: 0.4rem 0;
  }
  .intro code,
  code {
    background: var(--panel-2);
    border-radius: 4px;
    padding: 0.05rem 0.3rem;
    font-size: 0.85em;
  }
  .intro a,
  .urlbox a {
    color: var(--accent);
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
  .codebox {
    display: flex;
    gap: 0.5rem;
    margin-top: 0.4rem;
    flex-wrap: wrap;
  }
  .codebox input {
    flex: 1 1 320px;
    padding: 0.4rem 0.5rem;
    font-family: monospace;
    background: var(--panel-2);
    color: var(--fg);
    border: 1px solid var(--border);
    border-radius: 4px;
  }
  .keypath {
    margin-top: 1.25rem;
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
    font-family: monospace;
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
