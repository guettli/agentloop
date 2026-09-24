<script lang="ts">
  // Self-service "Reconnect Gemini" card. Gemini has no scriptable OAuth (see
  // internal/webui/geminiauth.go), so instead of a login link this stores the
  // Gemini API key from Google AI Studio. The daemon writes it to
  // ~/.gemini/.env; PV-free workers pull it with the fleet credential blob, so
  // gemini runs authenticate — no shell access to the daemon needed.
  //
  // Rendered on the Reconnect page beneath the Claude flow.
  import { onMount } from "svelte";
  import { api, ApiError, type GeminiAuthStatus } from "./api/client";
  import { geminiAuthState, refreshGeminiAuth } from "./geminiAuth.svelte";

  type Phase = "idle" | "saving" | "done";

  let phase = $state<Phase>("idle");
  let apiKey = $state("");
  let error = $state("");
  let result = $state<GeminiAuthStatus | null>(null);

  const status = $derived(geminiAuthState.status);

  onMount(() => {
    refreshGeminiAuth();
  });

  async function save() {
    if (!apiKey.trim()) return;
    error = "";
    phase = "saving";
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
    apiKey = "";
    error = "";
    result = null;
    refreshGeminiAuth();
  }
</script>

<div class="gemini">
  <h2>Reconnect Gemini</h2>

  <p class="intro">
    Runs on the <code>gemini</code> agent authenticate with a Google AI Studio
    API key stored on the daemon (Gemini has no scriptable browser login for
    headless servers). Paste a key from
    <a
      href="https://aistudio.google.com/app/apikey"
      target="_blank"
      rel="noopener noreferrer">Google AI Studio</a
    > to connect. Note: an API key bills against its own quota, not a Gemini
    subscription.
  </p>

  <section class="statuscard" class:bad={geminiAuthState.loaded && !status?.connected}>
    {#if !geminiAuthState.loaded}
      <span class="muted">Checking current status…</span>
    {:else if !status?.connected}
      <strong>Not connected.</strong> No Gemini API key on the daemon.
    {:else}
      <strong class="ok">Connected.</strong>
      {#if status.keyHint}<span class="badge">{status.keyHint}</span>{/if}
      {#if status.oauth}<span class="muted">(a Sign-in-with-Google token also exists)</span>{/if}
    {/if}
  </section>

  {#if error}
    <div class="error" role="alert">{error}</div>
  {/if}

  {#if phase === "done"}
    <div class="success" role="status">
      <strong>Saved.</strong>
      {#if result?.validated}
        Key verified against the Gemini API. New gemini runs will authenticate.
      {:else}
        {result?.detail ?? "Key stored."} New gemini runs will use it.
      {/if}
    </div>
    <button class="link" onclick={reset}>Change key</button>
  {:else}
    <div class="codebox">
      <input
        type="password"
        bind:value={apiKey}
        placeholder="Paste Gemini API key (AIza…)"
        autocomplete="off"
        spellcheck="false"
        onkeydown={(e) => e.key === "Enter" && save()}
      />
      <button
        class="primary"
        onclick={save}
        disabled={phase === "saving" || !apiKey.trim()}
      >
        {phase === "saving" ? "Verifying…" : "Save key"}
      </button>
    </div>
    {#if status?.connected}
      <button class="link danger" onclick={disconnect}>Disconnect</button>
    {/if}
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
  .intro code,
  code {
    background: var(--panel-2);
    border-radius: 4px;
    padding: 0.05rem 0.3rem;
    font-size: 0.85em;
  }
  .intro a {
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
