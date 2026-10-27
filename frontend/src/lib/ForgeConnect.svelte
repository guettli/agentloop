<script lang="ts">
  import { api, ApiError, type ForgeConnectRequest } from "./api/client";
  import { refreshMe } from "./state.svelte";
  import { refreshForgeAuth } from "./forgeAuth.svelte";

  let { onclose }: { onclose: () => void } = $props();

  let provider = $state<ForgeConnectRequest["provider"]>("github");
  let domain = $state("github.com");
  let token = $state("");
  let busy = $state(false);
  let error = $state<string | null>(null);

  // Split an error message on inline URLs (absolute http(s) links and
  // same-origin /docs/… paths) so the "…AGENTLOOP_TOKEN_ENC_KEY is unset —
  // see /docs/web-ui#forge-identities" 400 renders the docs path as a real
  // clickable hyperlink rather than the literal string the server sent.
  type ErrorPart = { text: string; href?: string };
  const urlRe = /(https?:\/\/[^\s)]+|\/docs\/[A-Za-z0-9/#_-]+)/g;
  function errorParts(msg: string): ErrorPart[] {
    const parts: ErrorPart[] = [];
    let last = 0;
    for (const m of msg.matchAll(urlRe)) {
      const start = m.index ?? 0;
      if (start > last) parts.push({ text: msg.slice(last, start) });
      parts.push({ text: m[0], href: m[0] });
      last = start + m[0].length;
    }
    if (last < msg.length) parts.push({ text: msg.slice(last) });
    return parts;
  }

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
      // Clear the "your token was rejected" banner right away.
      await refreshForgeAuth();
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
        <p class="error">
          {#each errorParts(error) as part}
            {#if part.href}
              <a href={part.href} target="_blank" rel="noopener">{part.text}</a>
            {:else}
              {part.text}
            {/if}
          {/each}
        </p>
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
