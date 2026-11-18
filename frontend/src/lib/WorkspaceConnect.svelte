<script lang="ts">
  // How to reach one ready workspace (#1516 B4): an "Open in VS Code" link
  // and the ssh command, both through the one-time wildcard block in
  // ~/.ssh/config (SSH access); a per-workspace block when the repo name
  // does not fit a host alias.
  import type { Workspace } from "./api/client";
  import { sshConfig, sshTarget, vscodeLink, workspaceFolder } from "./workspaceSSH";

  let { repo, ws }: { repo: string; ws: Workspace } = $props();

  const link = $derived(vscodeLink(repo, ws));
  const target = $derived(sshTarget(repo, ws));
</script>

{#if link && target}
  <p style="margin:0.25rem 0">
    <a class="button primary" href={link}>Open in VS Code</a>
  </p>
  <p class="muted" style="margin:0.25rem 0 0.75rem">
    Terminal: <code class="sel">ssh {target}</code> (checkout in <code>{workspaceFolder}</code>).
    Needs the one-time setup under <em>SSH access</em> on the repo's Workspaces tab: the
    <code>agentloop</code> binary, an <code>ssh</code> token and the <code>Host agentloop--*</code>
    block. JetBrains Gateway and Cursor take the same host.
  </p>
{:else}
  {#if !ws.sshUser}
    <p class="muted">
      The workspace's sshd did not report its login name (still starting, or an image from before SSH
      access); replace <code>&lt;login&gt;</code>.
    </p>
  {/if}
  <p>Add to <code>~/.ssh/config</code>:</p>
  <pre class="block">{sshConfig(repo, ws)}</pre>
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
