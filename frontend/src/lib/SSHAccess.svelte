<script lang="ts">
  // The caller's SSH public keys and the token for `agentloop ssh-proxy`
  // (#1516 B2). A new workspace authorizes its owner's keys; running
  // workspaces keep the keys they started with.
  import { onMount } from "svelte";
  import { api, ApiError, type SSHKey } from "./api/client";
  import { loadServerInfo, serverInfo } from "./serverInfo";
  import { sshSetupConfig, tokenFileName } from "./workspaceSSH";

  let { onKeysChanged }: { onKeysChanged?: (n: number) => void } = $props();

  let keys = $state<SSHKey[]>([]);
  let loaded = $state(false);
  let error = $state<string | null>(null);
  let newKey = $state("");
  let adding = $state(false);
  let token = $state<string | null>(null);
  let minting = $state(false);

  const tokenDays = 90;
  const origin = location.origin;
  // Download next to the old binary, then rename over it: rewriting a
  // running or signed binary in place fails (ETXTBSY) or gets it killed
  // (macOS code signature).
  const installUnix =
    `mkdir -p ~/.local/bin && curl -fsSL -o ~/.local/bin/agentloop.new \\\n` +
    `  "${origin}/downloads/agentloop/$(uname -s | tr A-Z a-z)/$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')" \\\n` +
    `  && chmod +x ~/.local/bin/agentloop.new && mv -f ~/.local/bin/agentloop.new ~/.local/bin/agentloop`;
  const installWindows =
    `$ProgressPreference = 'SilentlyContinue'\n` +
    `$arch = if ([Runtime.InteropServices.RuntimeInformation]::OSArchitecture -eq 'Arm64') {'arm64'} else {'amd64'}\n` +
    `New-Item -ItemType Directory -Force "$env:USERPROFILE\\bin" | Out-Null\n` +
    `Invoke-WebRequest -UseBasicParsing -OutFile "$env:USERPROFILE\\bin\\agentloop.new.exe" "${origin}/downloads/agentloop/windows/$arch"\n` +
    `Move-Item -Force "$env:USERPROFILE\\bin\\agentloop.new.exe" "$env:USERPROFILE\\bin\\agentloop.exe"`;

  function formatError(e: unknown): string {
    if (e instanceof ApiError) return e.message;
    return e instanceof Error ? e.message : String(e);
  }

  async function load() {
    try {
      keys = await api.listSSHKeys();
      error = null;
      onKeysChanged?.(keys.length);
    } catch (e) {
      error = formatError(e);
    }
    loaded = true;
  }

  async function add(e: Event) {
    e.preventDefault();
    adding = true;
    error = null;
    try {
      const k = await api.addSSHKey(newKey);
      keys = [...keys, k];
      newKey = "";
      onKeysChanged?.(keys.length);
    } catch (err) {
      error = formatError(err);
    } finally {
      adding = false;
    }
  }

  async function remove(k: SSHKey) {
    error = null;
    try {
      await api.deleteSSHKey(k.id);
      keys = keys.filter((x) => x.id !== k.id);
      onKeysChanged?.(keys.length);
    } catch (err) {
      error = formatError(err);
    }
  }

  async function mint() {
    minting = true;
    error = null;
    try {
      const t = await api.createSSHToken(tokenDays * 86400);
      token = t.plaintext;
    } catch (err) {
      error = formatError(err);
    } finally {
      minting = false;
    }
  }

  onMount(() => {
    void load();
    loadServerInfo();
  });
</script>

<details class="card ssh">
  <summary><strong>SSH access</strong> <span class="muted">— {keys.length} key{keys.length === 1 ? "" : "s"}</span></summary>
  <p class="muted">
    Workspaces you create accept these public keys. <code>ssh</code> reaches a
    workspace through AgentLoop over HTTPS, with
    <code>agentloop ssh-proxy</code> as <code>ProxyCommand</code>. Set it up
    once per machine; after that each ready workspace's <em>Connect</em>
    button shows an <em>Open in VS Code</em> link and the <code>ssh</code>
    command. A key added or removed here applies to workspaces created
    afterwards.
  </p>

  <h4 style="margin:0.75rem 0 0.25rem">Set up this machine</h4>
  <ol class="setup">
    <li>
      Install the <code>agentloop</code> client (built with this server; <code>~/.local/bin</code> must be on your <code>PATH</code>).
      Linux and macOS:
      <pre class="block">{installUnix}</pre>
      Windows (PowerShell; then put the folder on your <code>PATH</code>):
      <pre class="block">{installWindows}</pre>
    </li>
    <li>
      Sign in. It shows a code to approve on this site, stores a token and adds your SSH key:
      <pre class="block">agentloop login --server {origin}</pre>
    </li>
    <li>
      Add the block it prints to <code>~/.ssh/config</code>. It names <code>agentloop</code> by its full
      path, because an IDE started from the desktop often has a shorter <code>PATH</code> than your shell;
      the generic block below relies on <code>PATH</code>.
    </li>
  </ol>
  <p class="muted">Or by hand: add your key and create a token below.</p>
  {#if error}<p class="error">{error}</p>{/if}
  {#if loaded && keys.length > 0}
    <table>
      <tbody>
        {#each keys as k (k.id)}
          <tr>
            <td><code>{k.fingerprint}</code></td>
            <td>{k.comment ?? ""}</td>
            <td style="text-align:right"><button type="button" onclick={() => remove(k)}>Remove</button></td>
          </tr>
        {/each}
      </tbody>
    </table>
  {/if}
  <form class="row" style="gap:0.5rem;align-items:flex-end;margin:0.5rem 0" onsubmit={add}>
    <label class="field" style="margin:0;flex:1">
      <span>Public key</span>
      <input
        type="text"
        bind:value={newKey}
        placeholder="ssh-ed25519 AAAA… you@laptop (content of ~/.ssh/id_ed25519.pub)"
        autocomplete="off"
        spellcheck="false"
      />
    </label>
    <button type="submit" disabled={adding || newKey.trim() === ""}>{adding ? "Adding…" : "Add key"}</button>
  </form>

  <h4 style="margin:0.75rem 0 0.25rem">Token for ssh-proxy</h4>
  <p class="muted" style="margin:0 0 0.5rem">
    <code>agentloop ssh-proxy</code> needs an API token with the
    <code>ssh</code> scope. It works on the SSH tunnel to your own workspaces
    and nowhere else in AgentLoop, not even for reading. It is valid for
    {tokenDays} days and shown only once.
  </p>
  {#if token}
    <pre class="block">{token}</pre>
    <p>
      Save it on your machine without putting it into your shell history: run
      the command below, paste the token, press Enter and then Ctrl-D.
    </p>
    <pre class="block">mkdir -p ~/.config/agentloop/tokens && (umask 077 && cat &gt; ~/.config/agentloop/tokens/{tokenFileName()})</pre>
  {:else}
    <button type="button" onclick={mint} disabled={minting}>{minting ? "Creating…" : "Create token"}</button>
  {/if}

  <h4 style="margin:0.75rem 0 0.25rem">~/.ssh/config</h4>
  <p class="muted" style="margin:0 0 0.5rem">
    Add this block once; it covers every workspace of this AgentLoop, including
    ones created later. It needs the <code>agentloop</code> binary on your
    <code>PATH</code>.
  </p>
  {#if $serverInfo.state === "loading"}
    <p class="muted">Loading…</p>
  {:else if $serverInfo.state === "error"}
    <p class="error">
      Could not load the server's ssh settings: {$serverInfo.error}.
      <button type="button" onclick={() => loadServerInfo(true)}>Retry</button>
    </p>
  {:else if $serverInfo.info.sshAliasPrefix}
    <pre class="block">{sshSetupConfig($serverInfo.info.sshAliasPrefix)}</pre>
  {:else}
    <p class="error">
      No shared block: {$serverInfo.info.sshAliasError ?? "no prefix"}. Each workspace's <em>Connect</em> shows a
      block of its own.
    </p>
  {/if}
</details>

<style>
  .setup li {
    margin-bottom: 0.5rem;
  }
  .ssh summary {
    cursor: pointer;
  }
  .block {
    white-space: pre-wrap;
    word-break: break-all;
    user-select: all;
  }
</style>
