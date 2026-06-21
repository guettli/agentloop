<script lang="ts">
  import { api, ApiError, type ForgeConnectRequest } from "./api/client";
  import { refreshMe } from "./state.svelte";

  let { onclose }: { onclose: () => void } = $props();

  let provider = $state<ForgeConnectRequest["provider"]>("github");
  let domain = $state("github.com");
  let token = $state("");
  let busy = $state(false);
  let error = $state<string | null>(null);

  // Default the domain to each provider's public host when switched, so the
  // common case needs no typing.
  function onProvider() {
    if (provider === "github") domain = "github.com";
    else if (provider === "gitea") domain = "codeberg.org";
    else domain = "gitlab.com";
  }

  async function submit(e: Event) {
    e.preventDefault();
    busy = true;
    error = null;
    try {
      await api.connectForge({ provider, domain: domain.trim(), token: token.trim() });
      await refreshMe();
      onclose();
    } catch (err) {
      error = err instanceof ApiError ? err.message : String(err);
    } finally {
      busy = false;
    }
  }
</script>

<div class="modal-backdrop" role="dialog" aria-modal="true">
  <div class="modal">
    <h2>Connect your forge account</h2>
    <p class="muted">
      Actions you take here (relabel, comment, mark urgent) run as your forge
      user, not the bot. Paste a Personal Access Token with repo / issue write
      scope. It is verified, then stored encrypted — never shown again.
    </p>
    <form onsubmit={submit}>
      <label class="field">
        <span>Provider</span>
        <select bind:value={provider} onchange={onProvider}>
          <option value="github">GitHub</option>
          <option value="gitea">Gitea / Forgejo / Codeberg</option>
          <option value="gitlab">GitLab</option>
        </select>
      </label>
      <label class="field">
        <span>Forge domain</span>
        <input bind:value={domain} placeholder="github.com" autocomplete="off" />
      </label>
      <label class="field">
        <span>Personal Access Token</span>
        <input bind:value={token} type="password" placeholder="ghp_…" autocomplete="off" />
      </label>
      {#if error}
        <p class="error">{error}</p>
      {/if}
      <div class="actions">
        <button type="submit" class="primary" disabled={busy || !token.trim() || !domain.trim()}>
          {busy ? "Verifying…" : "Connect"}
        </button>
        <button type="button" onclick={onclose} disabled={busy}>Cancel</button>
      </div>
    </form>
  </div>
</div>
