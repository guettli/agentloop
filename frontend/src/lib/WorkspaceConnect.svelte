<script lang="ts">
  // How to reach one ready workspace (#1516 B4): an "Open in VS Code" link
  // and the ssh command, both through the one-time wildcard block in
  // ~/.ssh/config (SSH access); a per-workspace block when the repo name
  // does not fit a host alias.
  import type { Workspace } from "./api/client";
  import { onMount } from "svelte";
  import { loadServerInfo, serverInfo } from "./serverInfo";
  import { sshConfig, sshTarget, sshUsableRepo, vscodeLink, workspaceFolder } from "./workspaceSSH";

  let { repo, ws }: { repo: string; ws: Workspace } = $props();

  onMount(loadServerInfo);
  const prefix = $derived($serverInfo.state === "ok" ? $serverInfo.info.sshAliasPrefix : undefined);
  const target = $derived(sshTarget(prefix, repo, ws));
  // Why there is no shared-block target, for the fallback's explanation.
  const noAliasReason = $derived(
    $serverInfo.state === "error"
      ? `the server's ssh settings could not be loaded (${$serverInfo.error})`
      : $serverInfo.state === "ok" && !$serverInfo.info.sshAliasPrefix
        ? `this server has no shared block (${$serverInfo.info.sshAliasError ?? "no prefix"})`
        : "this repo's name does not fit the shared block",
  );
</script>

{#if $serverInfo.state === "loading"}
  <p class="muted">Loading…</p>
{:else if target}
  <p style="margin:0.25rem 0">
    <a class="button primary" href={vscodeLink(target)}>Open in VS Code</a>
  </p>
  <p class="muted" style="margin:0.25rem 0 0.75rem">
    Terminal: <code class="sel">ssh {target}</code> (checkout in <code>{workspaceFolder}</code>).
    Needs the one-time setup under <em>SSH access</em> on the repo's Workspaces tab: the
    <code>agentloop</code> binary, an <code>ssh</code> token and the <code>Host {prefix}--*</code>
    block. JetBrains Gateway and Cursor take the same host. A paused workspace starts when you
    connect; set VS Code's <code>remote.SSH.connectTimeout</code> to 180 so it waits for that.
  </p>
{:else if !sshUsableRepo(repo)}
  <p class="error">
    The repo name <code>{repo}</code> has characters that cannot go into an ssh
    <code>ProxyCommand</code> unquoted; SSH access needs a repo name of letters, digits,
    <code>.</code>, <code>_</code> and <code>-</code>.
  </p>
{:else}
  {#if !ws.sshUser}
    <p class="muted">
      The workspace's sshd did not report its login name (still starting, or an image from before SSH
      access); replace <code>&lt;login&gt;</code>.
    </p>
  {/if}
  <p>Add to <code>~/.ssh/config</code> ({noAliasReason}):</p>
  <pre class="block">{sshConfig(repo, ws)}</pre>
  {#if ws.sshUser}
    <p style="margin:0.25rem 0">
      <a class="button primary" href={vscodeLink(ws.name)}>Open in VS Code</a>
    </p>
  {/if}
  <p class="muted">
    Then <code>ssh {ws.name}</code>, or in VS Code <em>Remote-SSH: Connect to Host…</em> and pick
    <code>{ws.name}</code>. Needs the <code>agentloop</code> binary and an <code>ssh</code> token
    (see <em>SSH access</em>).
  </p>
{/if}

<style>
  .block {
    white-space: pre;
    overflow-x: auto;
    user-select: all;
  }
  .sel {
    user-select: all;
  }
</style>
