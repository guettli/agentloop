<script lang="ts">
  // Approval page of `agentloop login` (#1516 B4). The user types the code
  // the CLI shows; it is never taken from the URL, so a link someone else
  // sends cannot get their login approved with one click.
  import { api, ApiError, type CLILoginDetails, type CLILoginDecision } from "../lib/api/client";

  let code = $state("");
  let details = $state<CLILoginDetails | null>(null);
  let result = $state<CLILoginDecision | null>(null);
  let error = $state<string | null>(null);
  let busy = $state(false);

  function formatError(e: unknown): string {
    if (e instanceof ApiError) return e.message;
    return e instanceof Error ? e.message : String(e);
  }

  async function lookup(e: Event) {
    e.preventDefault();
    busy = true;
    error = null;
    try {
      details = await api.lookupCLILogin(code);
    } catch (err) {
      error = formatError(err);
    } finally {
      busy = false;
    }
  }

  async function decide(approve: boolean) {
    if (!details) return;
    busy = true;
    error = null;
    try {
      result = await api.decideCLILogin(details.userCode, approve);
    } catch (err) {
      error = formatError(err);
    } finally {
      busy = false;
    }
  }

  function reset() {
    code = "";
    details = null;
    result = null;
    error = null;
  }
</script>

<div class="card" style="max-width:40rem">
  <h2 style="margin-top:0">Approve an agentloop CLI login</h2>
  {#if result}
    {#if result.status === "approved"}
      <p>Approved. The CLI receives its token within a few seconds; you can close this page.</p>
      {#if result.keyAdded}
        <p class="muted">The CLI's SSH key was added to your keys; new workspaces accept it.</p>
      {:else if result.keyProblem}
        <p class="muted">SSH key: {result.keyProblem}.</p>
      {/if}
    {:else}
      <p>Denied. The CLI gets no token.</p>
    {/if}
    <button type="button" onclick={reset}>Another code</button>
  {:else if details}
    <p>
      Approve only if <strong>you</strong> just ran <code>agentloop login</code> and it shows
      <code>{details.userCode}</code>. Whoever started this login gets SSH access to your workspaces.
    </p>
    <table>
      <tbody>
        <tr><th style="text-align:left">Computer</th><td><code>{details.client}</code></td></tr>
        <tr>
          <th style="text-align:left">Started from</th>
          <td><code>{details.from}</code> <span class="muted">(address as seen by AgentLoop)</span></td>
        </tr>
        {#if details.keyFingerprint}
          <tr>
            <th style="text-align:left">SSH key</th>
            <td>
              <code>{details.keyFingerprint}</code>
              {#if details.keyComment}<span class="muted">comment, set by the CLI: {details.keyComment}</span>{/if}
            </td>
          </tr>
        {/if}
        <tr>
          <th style="text-align:left">Expires</th>
          <td>{new Date(details.expiresAt).toLocaleTimeString()}</td>
        </tr>
      </tbody>
    </table>
    <p class="muted">
      Approving creates a token that only opens the SSH tunnel to your own workspaces (90 days; it can be
      revoked like any API token){details.keyFingerprint ? " and adds the SSH key to your keys" : ""}.
    </p>
    {#if error}<p class="error">{error}</p>{/if}
    <div class="row" style="gap:0.5rem">
      <button type="button" class="primary" disabled={busy} onclick={() => decide(true)}>Approve</button>
      <button type="button" disabled={busy} onclick={() => decide(false)}>Deny</button>
      <button type="button" disabled={busy} onclick={reset}>Back</button>
    </div>
  {:else}
    <p class="muted">Type the code that <code>agentloop login</code> shows in your terminal.</p>
    <form class="row" style="gap:0.5rem;align-items:flex-end" onsubmit={lookup}>
      <label class="field" style="margin:0;flex:1">
        <span>Code</span>
        <input type="text" bind:value={code} placeholder="BCDF-GHJK" autocomplete="off" spellcheck="false" />
      </label>
      <button type="submit" class="primary" disabled={busy || code.trim() === ""}>Continue</button>
    </form>
    {#if error}<p class="error">{error}</p>{/if}
  {/if}
</div>
