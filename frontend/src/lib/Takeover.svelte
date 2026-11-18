<script lang="ts">
  // Developer takeover of an issue (#1516 B3): open the agent's PR branch in
  // an IDE workspace, work and push there, then hand the issue back so the
  // agent continues in its own session on the new branch head.
  import { onDestroy } from "svelte";
  import { api, ApiError, type IssueTakeoverState, type Workspace } from "./api/client";
  import { sshConfig } from "./workspaceSSH";

  let {
    loop,
    number,
    running,
    canTakeOver,
  }: { loop: string; number: number; running: boolean; canTakeOver: boolean } = $props();

  let tk = $state<IssueTakeoverState>({});
  let workspace = $state<Workspace | null>(null);
  let error = $state<string | null>(null);
  let busy = $state(false);
  let message = $state("");
  let deleteWorkspace = $state(false);
  let timer: ReturnType<typeof setTimeout> | undefined;
  let alive = true;

  function formatError(e: unknown): string {
    if (e instanceof ApiError) return e.message;
    return e instanceof Error ? e.message : String(e);
  }

  async function load() {
    clearTimeout(timer);
    try {
      tk = await api.getIssueTakeover(loop, number);
      const name = tk.hold?.workspace;
      if (name) {
        const list = await api.listRepoWorkspaces(loop);
        workspace = list.find((w) => w.name === name) ?? null;
      } else {
        workspace = null;
      }
    } catch (e) {
      if (!(e instanceof ApiError && e.status === 503)) error = formatError(e);
    }
    if (!alive) return;
    // Poll while something is in motion: a workspace starting, or a
    // handback waiting for the agent.
    if ((tk.hold && !workspace?.ready) || tk.handback) {
      timer = setTimeout(() => void load(), 5000);
    }
  }

  async function takeOver() {
    busy = true;
    error = null;
    try {
      const res = await api.takeOverIssue(loop, number);
      tk = { hold: res.hold };
      workspace = res.workspace;
      void load();
    } catch (e) {
      error = formatError(e);
    } finally {
      busy = false;
    }
  }

  async function handBack() {
    busy = true;
    error = null;
    try {
      const hb = await api.handBackIssue(loop, number, { message: message.trim(), deleteWorkspace });
      tk = { handback: hb };
      workspace = null;
      message = "";
      void load();
    } catch (e) {
      error = formatError(e);
    } finally {
      busy = false;
    }
  }

  $effect(() => {
    void loop;
    void number;
    void load();
  });
  onDestroy(() => {
    alive = false;
    clearTimeout(timer);
  });
</script>

{#if tk.hold}
  <div class="card" style="margin-top:1rem">
    <h3>Taken over by {tk.hold.owner}</h3>
    <p class="muted" style="margin:0 0 0.5rem">
      The agent leaves this issue alone (no runs, no merge) until it is handed back. Work on
      <code>{tk.hold.branch}</code> and push with your own git credentials; only pushed commits reach the agent.
    </p>
    {#if workspace}
      {#if workspace.ready}
        <pre class="block">{sshConfig(loop, workspace)}</pre>
        <p class="muted" style="margin:0.25rem 0 0.75rem">
          Add this to <code>~/.ssh/config</code>, then <code>code --remote ssh-remote+{workspace.name} /data/workspace</code>
          or in VS Code <em>Remote-SSH: Connect to Host…</em>. Needs the <code>agentloop</code> binary and an
          <code>ssh</code> token in <code>~/.config/agentloop/token</code> (repo page → Workspaces → SSH access).
        </p>
      {:else}
        <p class="muted">Workspace <code>{workspace.name}</code> is starting ({workspace.reason || "pending"})…</p>
      {/if}
    {:else if tk.hold.workspace}
      <p class="muted">Workspace <code>{tk.hold.workspace}</code> is gone; push from anywhere, then hand back.</p>
    {/if}
    <label class="field">
      <span>Message for the agent (optional)</span>
      <textarea bind:value={message} placeholder="What you changed, what the agent should do next…" disabled={busy}></textarea>
    </label>
    <label style="display:flex;gap:0.4rem;align-items:center;margin:0.4rem 0">
      <input type="checkbox" bind:checked={deleteWorkspace} disabled={busy || !tk.hold.workspace} />
      Delete the workspace (whatever is not pushed is lost)
    </label>
    {#if error}<p class="error">{error}</p>{/if}
    <div class="actions">
      <button class="primary" onclick={handBack} disabled={busy}>Hand back to the agent</button>
    </div>
  </div>
{:else if tk.handback}
  <div class="card" style="margin-top:1rem">
    <h3>Handed back</h3>
    <p class="muted" style="margin:0">
      {tk.handback.by} handed the issue back; the agent continues in its session on <code>{tk.handback.branch}</code>
      with the loop's next PR-feedback poll.
    </p>
    {#if canTakeOver}
      {#if error}<p class="error">{error}</p>{/if}
      <div class="actions">
        <button onclick={takeOver} disabled={busy || running}>Take over again</button>
      </div>
    {/if}
  </div>
{:else if canTakeOver}
  <div class="card" style="margin-top:1rem">
    <h3>Open in IDE</h3>
    <p class="muted" style="margin:0 0 0.5rem">
      Pause the agent on this issue and get a workspace with the PR branch checked out. Hand it back when you are done;
      the agent continues in its own session.
    </p>
    {#if error}<p class="error">{error}</p>{/if}
    <div class="actions">
      <button onclick={takeOver} disabled={busy || running}>Open in IDE</button>
    </div>
  </div>
{/if}
