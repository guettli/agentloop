<script lang="ts">
  // IDE workspaces of one repo's loop (#1516 B1): create one for a branch,
  // watch it become ready, stop it. A workspace is an agent-sandbox
  // SandboxClaim; stopping deletes it with its Pod. SSH goes through
  // `agentloop ssh-proxy` (B2); the Connect button shows the VS Code link and
  // the ssh command (B4).
  import { onDestroy } from "svelte";
  import { api, ApiError, type Workspace } from "./api/client";
  import SSHAccess from "./SSHAccess.svelte";
  import WorkspaceConnect from "./WorkspaceConnect.svelte";

  let { repo }: { repo: string } = $props();

  let workspaces = $state<Workspace[]>([]);
  let loaded = $state(false);
  let error = $state<string | null>(null);
  let unavailable = $state<string | null>(null);
  let branch = $state("");
  let creating = $state(false);
  let stopping = $state<Record<string, boolean>>({});
  let confirmStop = $state<Workspace | null>(null);
  let showSSH = $state<Workspace | null>(null);
  let keyCount = $state<number | null>(null);
  let timer: ReturnType<typeof setTimeout> | undefined;
  // generation identifies the current repo's polling loop: a response for an
  // earlier repo, or one arriving after the tab closed, is dropped and does
  // not schedule another poll.
  let generation = 0;
  let alive = true;

  function formatError(e: unknown): string {
    if (e instanceof ApiError) return e.message;
    return e instanceof Error ? e.message : String(e);
  }

  async function load(gen: number) {
    const forRepo = repo;
    try {
      const list = await api.listRepoWorkspaces(forRepo);
      if (gen !== generation || !alive) return;
      workspaces = applyPending(list);
      error = null;
      unavailable = null;
    } catch (e) {
      if (gen !== generation || !alive) return;
      // 503: workspaces are not enabled on this daemon. Anything else (a
      // cluster hiccup) is shown and retried.
      if (e instanceof ApiError && e.status === 503) {
        unavailable = e.message;
      } else {
        error = formatError(e);
      }
    }
    loaded = true;
    schedule(gen);
  }

  // Poll faster while a workspace is still starting, slower after an error.
  function schedule(gen: number) {
    clearTimeout(timer);
    if (gen !== generation || !alive || unavailable) return;
    const starting = workspaces.some((w) => !w.ready && !w.suspended) || Object.keys(pending).length > 0;
    const delay = error ? 30000 : starting ? 3000 : 15000;
    timer = setTimeout(() => void load(gen), delay);
  }

  async function create(e: Event) {
    e.preventDefault();
    creating = true;
    error = null;
    try {
      const ws = await api.createRepoWorkspace(repo, { branch: branch.trim() });
      workspaces = [ws, ...workspaces.filter((w) => w.name !== ws.name)];
      branch = "";
      schedule(generation);
    } catch (err) {
      error = formatError(err);
    } finally {
      creating = false;
    }
  }

  let toggling = $state<Record<string, boolean>>({});
  // A pause or resume the server does not show yet: the target state and
  // since when. Until it does (or two minutes pass) the list keeps the
  // target state and polls fast.
  let pending: Record<string, { suspended: boolean; since: number }> = {};

  function applyPending(list: Workspace[]): Workspace[] {
    const now = Date.now();
    return list.map((w) => {
      const p = pending[w.name];
      if (!p) return w;
      const done = p.suspended ? !!w.suspended : w.ready;
      if (done || now - p.since > 120000) {
        delete pending[w.name];
        return w;
      }
      return { ...w, suspended: p.suspended, ready: false, reason: p.suspended ? "Suspending" : "Resuming" };
    });
  }

  // Pause or resume a workspace (#1551); the list poll shows the new state.
  async function setPaused(ws: Workspace, pause: boolean) {
    toggling = { ...toggling, [ws.name]: true };
    error = null;
    try {
      if (pause) await api.suspendRepoWorkspace(repo, ws.name);
      else await api.resumeRepoWorkspace(repo, ws.name);
      pending[ws.name] = { suspended: pause, since: Date.now() };
      workspaces = applyPending(workspaces);
      schedule(generation);
    } catch (err) {
      error = formatError(err);
    } finally {
      const { [ws.name]: _, ...rest } = toggling;
      toggling = rest;
    }
  }

  async function stop(ws: Workspace) {
    confirmStop = null;
    stopping = { ...stopping, [ws.name]: true };
    error = null;
    try {
      await api.deleteRepoWorkspace(repo, ws.name);
      workspaces = workspaces.filter((w) => w.name !== ws.name);
    } catch (err) {
      error = formatError(err);
    } finally {
      const { [ws.name]: _, ...rest } = stopping;
      stopping = rest;
    }
  }

  function age(iso: string): string {
    const s = Math.max(0, Math.round((Date.now() - new Date(iso).getTime()) / 1000));
    if (s < 60) return `${s}s`;
    if (s < 3600) return `${Math.round(s / 60)}m`;
    if (s < 86400) return `${Math.round(s / 3600)}h`;
    return `${Math.round(s / 86400)}d`;
  }

  $effect(() => {
    void repo;
    const gen = ++generation;
    clearTimeout(timer);
    loaded = false;
    workspaces = [];
    pending = {};
    error = null;
    unavailable = null;
    void load(gen);
  });
  onDestroy(() => {
    alive = false;
    clearTimeout(timer);
  });
</script>

<div class="card">
  <h3 style="margin:0">Workspaces</h3>
  <p class="muted" style="margin:0.25rem 0 0.75rem">
    An IDE workspace runs the loop's worker environment (the same image the
    agents use) with a checkout of the chosen branch. Stopping it deletes the
    Pod and everything in it that was not pushed.
  </p>
  {#if unavailable}
    <p class="muted">{unavailable}</p>
  {:else}
    <form class="row" style="gap:0.5rem;align-items:flex-end;margin-bottom:0.75rem" onsubmit={create}>
      <label class="field" style="margin:0;flex:1">
        <span>Branch</span>
        <input
          type="text"
          bind:value={branch}
          placeholder="base branch"
          autocomplete="off"
          spellcheck="false"
        />
      </label>
      <button type="submit" class="primary" disabled={creating}>
        {creating ? "Creating…" : "Create workspace"}
      </button>
    </form>
    {#if keyCount === 0}
      <p class="muted">You have no SSH keys yet: add one under <em>SSH access</em> below before creating a workspace you want to log in to.</p>
    {/if}
    {#if error}<p class="error">{error}</p>{/if}
    {#if !loaded}
      <p class="muted">Loading…</p>
    {:else if workspaces.length === 0}
      <p class="muted">No workspaces.</p>
    {:else}
      <table>
        <thead>
          <tr>
            <th>Name</th>
            <th>Branch</th>
            <th>Owner</th>
            <th>Status</th>
            <th>Age</th>
            <th></th>
          </tr>
        </thead>
        <tbody>
          {#each workspaces as ws (ws.name)}
            <tr>
              <td><code>{ws.name}</code></td>
              <td>{#if ws.branch}<code>{ws.branch}</code>{:else}<span class="muted">base branch</span>{/if}</td>
              <td>{ws.owner}</td>
              <td>
                {#if ws.suspended}
                  <span class="badge grey" title="No Pod; the checkout and HOME are kept on its volume">paused</span>
                {:else if ws.ready}
                  <span class="badge green">ready</span>
                {:else if ws.reason.includes(": ")}
                  <!-- a stuck container, e.g. "clone-repo: CrashLoopBackOff" -->
                  <span class="badge red">{ws.reason}</span>
                  {#if ws.message}<div class="muted stuck"><code>{ws.message}</code></div>{/if}
                {:else}
                  <span class="badge grey" title={ws.message}>{ws.reason || "starting"}</span>
                {/if}
              </td>
              <td class="muted">{age(ws.createdAt)}</td>
              <td style="text-align:right;white-space:nowrap">
                {#if ws.ready}
                  <button type="button" onclick={() => (showSSH = ws)}>Connect</button>
                  <button type="button" disabled={toggling[ws.name]} onclick={() => setPaused(ws, true)}
                    title="Stop the Pod; the checkout and HOME stay on the workspace's volume">Pause</button>
                {:else if ws.suspended}
                  <button type="button" disabled={toggling[ws.name]} onclick={() => setPaused(ws, false)}>Resume</button>
                {/if}
                <button type="button" disabled={stopping[ws.name]} onclick={() => (confirmStop = ws)}>
                  {stopping[ws.name] ? "Stopping…" : "Stop"}
                </button>
              </td>
            </tr>
          {/each}
        </tbody>
      </table>
    {/if}
  {/if}
</div>

{#if !unavailable}
  <SSHAccess onKeysChanged={(n) => (keyCount = n)} />
{/if}

{#if showSSH}
  <div class="modal-backdrop" role="dialog" aria-modal="true" aria-label="SSH to workspace">
    <div class="modal">
      <h3 style="margin-top:0">Connect to <code>{showSSH.name}</code></h3>
      {#if showSSH.owner !== "" && showSSH.sshKeys === 0}
        <p class="error">This workspace was created without SSH keys; add a key and create a new workspace.</p>
      {/if}
      <WorkspaceConnect {repo} ws={showSSH} />
      <p class="muted">Only the workspace's owner can connect.</p>
      <div class="row" style="justify-content:flex-end">
        <button type="button" onclick={() => (showSSH = null)}>Close</button>
      </div>
    </div>
  </div>
{/if}

{#if confirmStop}
  <div class="modal-backdrop" role="dialog" aria-modal="true" aria-label="Confirm stop workspace">
    <div class="modal">
      <h3 style="margin-top:0">Stop workspace <code>{confirmStop.name}</code>?</h3>
      <p>The Pod is deleted. Changes that were not pushed are lost.</p>
      <div class="row" style="gap:0.5rem;justify-content:flex-end">
        <button type="button" onclick={() => (confirmStop = null)}>Cancel</button>
        <button type="button" class="danger" onclick={() => confirmStop && stop(confirmStop)}>Stop workspace</button>
      </div>
    </div>
  </div>
{/if}

<style>
  .stuck {
    font-size: 0.85em;
    margin-top: 0.25rem;
    max-width: 32rem;
    white-space: pre-wrap;
    word-break: break-word;
  }
</style>
