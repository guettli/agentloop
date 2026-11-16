<script lang="ts">
  import {
    api,
    ApiError,
    type RepoConfigView,
    type RepoIdentity,
    type RepoAlerts,
    type RepoInfra,
    type PromptView,
  } from "../lib/api/client";
  import { links, navigate } from "../lib/router";
  import PromptEditor from "./PromptEditor.svelte";
  import Workspaces from "../lib/Workspaces.svelte";

  let { repo }: { repo: string } = $props();

  let view = $state<RepoConfigView | null>(null);
  let loadError = $state<string | null>(null);
  let unavailable = $state(false);
  let loading = $state(true);

  // Tab is UI-only for now; a deep-link URL (?tab=prompts) could be added later
  // but the issue only asks for a Prompts tab on the detail page.
  let tab = $state<"config" | "prompts" | "workspaces">("config");

  // Prompt tab state — the list is loaded lazily the first time the tab opens
  // so the config-only workflow does not pay for a second fetch.
  let prompts = $state<PromptView[]>([]);
  let promptsLoaded = $state(false);
  let promptsLoading = $state(false);
  let promptsError = $state<string | null>(null);
  let editingPrompt = $state<PromptView | null>(null);
  let resetTarget = $state<PromptView | null>(null);
  let resetBusy = $state(false);
  let resetError = $state<string | null>(null);
  let promptsFlash = $state<string | null>(null);

  // Per-section local form state — seeded from the loaded view and rewritten
  // on save so an aborted edit does not leak into the next re-open.
  let identity = $state<RepoIdentity>(blankIdentity());
  let alerts = $state<RepoAlerts>(blankAlerts());
  let infra = $state<RepoInfra>(blankInfra());
  // Preflight probes edited one-per-line (a command may contain commas, so a
  // newline-separated textarea is used rather than the CSV inputs above).
  let infraPreflightCommands = $state("");
  // Comma-separated mirrors of the string[] fields — bound to inputs so the
  // user types the natural comma-separated form and we split on save.
  let identityUsernames = $state("");
  let identityBotUsernames = $state("");
  let identityExclusionLabels = $state("");
  let alertsNotifyURLs = $state("");
  let webhookSecret = $state("");

  let identityError = $state<string | null>(null);
  let alertsError = $state<string | null>(null);
  let infraError = $state<string | null>(null);
  let acpxConfig = $state("");
  let acpxError = $state<string | null>(null);
  let webhookError = $state<string | null>(null);
  let identityFlash = $state<string | null>(null);
  let alertsFlash = $state<string | null>(null);
  let infraFlash = $state<string | null>(null);
  let acpxFlash = $state<string | null>(null);
  let webhookFlash = $state<string | null>(null);
  let removeError = $state<string | null>(null);

  let identityBusy = $state(false);
  let alertsBusy = $state(false);
  let infraBusy = $state(false);
  let acpxBusy = $state(false);
  let webhookBusy = $state(false);
  let removeBusy = $state(false);
  let showRemove = $state(false);

  // Mirrors `config.DefaultNames`: names the server treats as "reset to
  // embedded default" on DELETE rather than removing the row. Kept as a small
  // constant here so the confirm-dialog copy reflects the actual semantics.
  const BUILTIN_NAMES: readonly string[] = ["plan", "code"];
  function isBuiltinName(name: string): boolean {
    return BUILTIN_NAMES.includes(name);
  }

  function displayRepoURL(u: string): string {
    return u.replace(/^https?:\/\//, "");
  }

  function blankIdentity(): RepoIdentity {
    return {
      repoURL: "",
      usernames: [],
      botUsernames: [],
      botUsername: "",
      exclusionLabels: [],
    };
  }
  function blankAlerts(): RepoAlerts {
    return {
      idleAlertWindowSeconds: 0,
      stuckAlertWindowSeconds: 0,
      supervisorNotifyURLs: [],
    };
  }
  function blankInfra(): RepoInfra {
    return { workerImage: "", devcontainer: false };
  }

  // splitCSV / joinCSV translate between the string[] the API takes and the
  // comma-separated free-text a form input holds. Blank entries and leading/
  // trailing whitespace are stripped so a stray "a, ,b" is not persisted.
  function splitCSV(s: string): string[] {
    return s
      .split(",")
      .map((v) => v.trim())
      .filter((v) => v !== "");
  }
  function joinCSV(a: string[] | undefined): string {
    return (a ?? []).join(", ");
  }

  function seedFromView(v: RepoConfigView) {
    view = v;
    identity = { ...v.identity };
    alerts = { ...v.alerts };
    infra = { ...v.infra };
    identityUsernames = joinCSV(v.identity.usernames);
    identityBotUsernames = joinCSV(v.identity.botUsernames);
    identityExclusionLabels = joinCSV(v.identity.exclusionLabels);
    alertsNotifyURLs = joinCSV(v.alerts.supervisorNotifyURLs);
    infraPreflightCommands = (v.infra.preflightCommands ?? []).join("\n");
    webhookSecret = "";
  }

  async function load() {
    loading = true;
    try {
      const v = await api.getRepo(repo);
      seedFromView(v);
      loadError = null;
      unavailable = false;
      // Separate endpoint (write-scoped, see the API docs). A failure is shown
      // in the acpx-config card only — the rest of the page stays usable.
      try {
        acpxConfig = (await api.getRepoAcpxConfig(repo)).acpxConfig;
        acpxError = null;
      } catch (e) {
        acpxError = formatError(e);
      }
    } catch (e) {
      if (e instanceof ApiError && e.status === 503 && e.code === "config-db-not-configured") {
        unavailable = true;
        loadError = null;
      } else {
        loadError = e instanceof Error ? e.message : String(e);
      }
    } finally {
      loading = false;
    }
  }

  $effect(() => {
    void repo;
    load();
  });

  function formatError(e: unknown): string {
    if (e instanceof ApiError) return e.message;
    return e instanceof Error ? e.message : String(e);
  }

  async function saveIdentity(e: Event) {
    e.preventDefault();
    identityBusy = true;
    identityError = null;
    identityFlash = null;
    try {
      const body = {
        repoURL: identity.repoURL,
        usernames: splitCSV(identityUsernames),
        botUsernames: splitCSV(identityBotUsernames),
        botUsername: identity.botUsername,
        exclusionLabels: splitCSV(identityExclusionLabels),
      };
      const updated = await api.updateRepoIdentity(repo, body);
      seedFromView(updated);
      identityFlash = "Identity saved";
    } catch (err) {
      identityError = formatError(err);
    } finally {
      identityBusy = false;
    }
  }

  async function saveAlerts(e: Event) {
    e.preventDefault();
    alertsBusy = true;
    alertsError = null;
    alertsFlash = null;
    try {
      const body = {
        idleAlertWindowSeconds: Number(alerts.idleAlertWindowSeconds) || 0,
        stuckAlertWindowSeconds: Number(alerts.stuckAlertWindowSeconds) || 0,
        supervisorNotifyURLs: splitCSV(alertsNotifyURLs),
      };
      const updated = await api.updateRepoAlerts(repo, body);
      seedFromView(updated);
      alertsFlash = "Alerts saved";
    } catch (err) {
      alertsError = formatError(err);
    } finally {
      alertsBusy = false;
    }
  }

  async function saveInfra(e: Event) {
    e.preventDefault();
    infraBusy = true;
    infraError = null;
    infraFlash = null;
    try {
      const preflightCommands = infraPreflightCommands
        .split("\n")
        .map((v) => v.trim())
        .filter((v) => v !== "");
      const body = {
        workerImage: infra.workerImage,
        devcontainer: infra.devcontainer,
        preflightCommands,
      };
      const updated = await api.updateRepoInfra(repo, body);
      seedFromView(updated);
      infraFlash = "Infra saved";
    } catch (err) {
      infraError = formatError(err);
    } finally {
      infraBusy = false;
    }
  }

  async function saveAcpxConfig(e: Event) {
    e.preventDefault();
    acpxBusy = true;
    acpxError = null;
    acpxFlash = null;
    try {
      const updated = await api.updateRepoAcpxConfig(repo, { acpxConfig });
      seedFromView(updated);
      acpxFlash = "acpx-config saved";
    } catch (err) {
      acpxError = formatError(err);
    } finally {
      acpxBusy = false;
    }
  }

  async function saveWebhook(e: Event) {
    e.preventDefault();
    // Empty means "leave the current secret in place" — this is the only place
    // the plaintext can be written and we deliberately never echo it back.
    if (webhookSecret === "") {
      webhookError = view?.webhook.webhookSecretSet
        ? "Enter a new secret (blank leaves the current one unchanged; use Clear to disable)."
        : "Enter a webhook secret (≥ 16 chars).";
      return;
    }
    webhookBusy = true;
    webhookError = null;
    webhookFlash = null;
    try {
      const updated = await api.updateRepoWebhook(repo, { webhookSecret });
      seedFromView(updated);
      webhookFlash = "Webhook secret updated";
    } catch (err) {
      webhookError = formatError(err);
    } finally {
      webhookBusy = false;
    }
  }

  async function clearWebhookSecret() {
    if (!confirm("Clear this repo's secret override? Delivery falls back to the daemon-wide default secret (receipt is not disabled unless the daemon has no default).")) {
      return;
    }
    webhookBusy = true;
    webhookError = null;
    webhookFlash = null;
    try {
      const updated = await api.updateRepoWebhook(repo, { webhookSecret: "" });
      seedFromView(updated);
      webhookFlash = "Secret override cleared — using the daemon default";
    } catch (err) {
      webhookError = formatError(err);
    } finally {
      webhookBusy = false;
    }
  }

  async function loadPrompts() {
    promptsLoading = true;
    promptsError = null;
    try {
      prompts = await api.listRepoPrompts(repo);
      promptsLoaded = true;
    } catch (err) {
      promptsError = formatError(err);
    } finally {
      promptsLoading = false;
    }
  }

  // openTab lazily loads the prompt list the first time the Prompts tab opens.
  function openTab(name: "config" | "prompts" | "workspaces") {
    tab = name;
    if (name === "prompts" && !promptsLoaded && !promptsLoading) {
      void loadPrompts();
    }
  }

  function onPromptSaved(updated: PromptView) {
    // Splice the returned view over the row we edited so the list refresh does
    // not flicker; a full reload also works but this keeps focus on the row.
    const i = prompts.findIndex((p) => p.name === updated.name);
    if (i >= 0) {
      prompts[i] = updated;
    } else {
      prompts = [...prompts, updated].sort((a, b) => a.name.localeCompare(b.name));
    }
    editingPrompt = null;
    promptsFlash = `Saved prompt "${updated.name}"`;
  }

  async function doReset() {
    if (!resetTarget) return;
    resetBusy = true;
    resetError = null;
    try {
      const result = await api.deleteRepoPrompt(repo, resetTarget.name);
      if (result) {
        // Built-in name: server returned the reset (embedded default) row.
        const i = prompts.findIndex((p) => p.name === result.name);
        if (i >= 0) prompts[i] = result;
        promptsFlash = `Reset "${result.name}" to the built-in default`;
      } else {
        // Custom name: server returned 204 and the row is gone.
        const name = resetTarget.name;
        prompts = prompts.filter((p) => p.name !== name);
        promptsFlash = `Deleted prompt "${name}"`;
      }
      resetTarget = null;
    } catch (err) {
      // The "last prompt" delete lands here as ApiError(400) — the message the
      // server sends (e.g. "repo has no prompts left") is surfaced inline.
      resetError = formatError(err);
    } finally {
      resetBusy = false;
    }
  }

  async function doRemove() {
    removeBusy = true;
    removeError = null;
    try {
      await api.deleteRepo(repo);
      navigate(links.repos());
    } catch (err) {
      removeError = formatError(err);
      removeBusy = false;
    }
  }
</script>

<div class="crumbs">
  <a href={links.dashboard()}>Dashboard</a> /
  <a href={links.repos()}>repos</a> / {repo}
</div>

{#if unavailable}
  <div class="card">
    <p class="muted">
      Config DB not configured on this server. Start the daemon with
      <code>--config-db</code> to edit repo configuration from the browser.
    </p>
  </div>
{:else}
  {#if loadError}<p class="error">{loadError}</p>{/if}
  {#if loading && !view}<p class="muted">Loading…</p>{/if}

  {#if view}
    <div class="row" style="align-items:baseline;gap:1rem;margin-bottom:0.25rem">
      <h2 style="margin:0;margin-right:auto">{view.name}</h2>
      <a href={links.repoChat(view.name)}>Chat →</a>
      <a href={links.loop(view.name)}>Issues →</a>
    </div>
    <p class="muted" style="margin:0 0 1rem;word-break:break-all">
      {#if view.identity.repoURL}
        <a href={view.identity.repoURL} target="_blank" rel="noreferrer">{displayRepoURL(view.identity.repoURL)}</a>
      {:else}
        —
      {/if}
    </p>

    <div class="tabs" role="tablist">
      <button
        type="button"
        role="tab"
        class="tab"
        class:active={tab === "config"}
        aria-selected={tab === "config"}
        onclick={() => openTab("config")}
      >Config</button>
      <button
        type="button"
        role="tab"
        class="tab"
        class:active={tab === "prompts"}
        aria-selected={tab === "prompts"}
        onclick={() => openTab("prompts")}
      >Prompts</button>
      <button
        type="button"
        role="tab"
        class="tab"
        class:active={tab === "workspaces"}
        aria-selected={tab === "workspaces"}
        onclick={() => openTab("workspaces")}
      >Workspaces</button>
    </div>

    {#if tab === "config"}
    <form class="card" onsubmit={saveIdentity}>
      <h3>Identity</h3>
      <label class="field">
        <span>Repo URL</span>
        <input bind:value={identity.repoURL} placeholder="https://github.com/owner/repo" />
      </label>
      <label class="field">
        <span>Usernames <span class="muted">(comma-separated allowlist of human issue authors)</span></span>
        <input bind:value={identityUsernames} placeholder="alice, bob" />
      </label>
      <label class="field">
        <span>Bot usernames <span class="muted">(comma-separated trusted forge automation accounts)</span></span>
        <input bind:value={identityBotUsernames} placeholder="github-actions[bot], dependabot[bot]" />
      </label>
      <label class="field">
        <span>Bot username <span class="muted">(the login this loop's PAT authenticates as, for @mentions)</span></span>
        <input bind:value={identity.botUsername} placeholder="agentloop-bot" />
      </label>
      <label class="field">
        <span>Exclusion labels <span class="muted">(comma-separated — issues carrying any are skipped)</span></span>
        <input bind:value={identityExclusionLabels} placeholder="NeedSupervisor, wontfix" />
      </label>
      {#if identityError}<p class="error">{identityError}</p>{/if}
      {#if identityFlash}<p class="ok">{identityFlash}</p>{/if}
      <div class="actions">
        <button type="submit" class="primary" disabled={identityBusy}>
          {identityBusy ? "Saving…" : "Save identity"}
        </button>
      </div>
    </form>

    <form class="card" style="margin-top:1rem" onsubmit={saveAlerts}>
      <h3>Alerts</h3>
      <label class="field">
        <span>Idle alert window (seconds) <span class="muted">(0 disables)</span></span>
        <input type="number" min="0" bind:value={alerts.idleAlertWindowSeconds} />
      </label>
      <label class="field">
        <span>Stuck alert window (seconds) <span class="muted">(0 disables)</span></span>
        <input type="number" min="0" bind:value={alerts.stuckAlertWindowSeconds} />
      </label>
      <label class="field">
        <span>Supervisor notify URLs <span class="muted">(comma-separated shoutrrr URLs — <a href="/docs/features#supervisor-notifications" target="_blank" rel="noopener">docs ↗</a>)</span></span>
        <input bind:value={alertsNotifyURLs} placeholder="slack://token@channel, smtp://…" />
      </label>
      {#if alertsError}<p class="error">{alertsError}</p>{/if}
      {#if alertsFlash}<p class="ok">{alertsFlash}</p>{/if}
      <div class="actions">
        <button type="submit" class="primary" disabled={alertsBusy}>
          {alertsBusy ? "Saving…" : "Save alerts"}
        </button>
      </div>
    </form>

    <form class="card" style="margin-top:1rem" onsubmit={saveInfra}>
      <h3>Infra</h3>
      <label class="field">
        <span>Worker image <span class="muted">(empty = cluster default)</span></span>
        <input bind:value={infra.workerImage} placeholder="ghcr.io/example/worker:latest" />
      </label>
      <label class="field row" style="align-items:center;gap:0.5rem">
        <input type="checkbox" style="width:auto" bind:checked={infra.devcontainer} />
        <span style="display:inline;margin:0">Devcontainer mode <span class="muted">(build worker from repo's <code>.devcontainer</code>)</span></span>
      </label>
      <label class="field">
        <span>Preflight probes <span class="muted">(one per line; run before the agent, e.g. <code>task analyze --help</code>)</span></span>
        <textarea
          bind:value={infraPreflightCommands}
          rows="3"
          placeholder={"task analyze --help\ndart --version"}
        ></textarea>
      </label>
      {#if infraError}<p class="error">{infraError}</p>{/if}
      {#if infraFlash}<p class="ok">{infraFlash}</p>{/if}
      <div class="actions">
        <button type="submit" class="primary" disabled={infraBusy}>
          {infraBusy ? "Saving…" : "Save infra"}
        </button>
      </div>
    </form>

    <form class="card" style="margin-top:1rem" onsubmit={saveAcpxConfig}>
      <h3>acpx-config</h3>
      <label class="field">
        <span>
          Agent configuration <span class="muted">
            (YAML: which agent to run, its flags, and the <code>tools:</code> a
            prompt's <code>tool:</code> selects from)
          </span>
        </span>
        <textarea bind:value={acpxConfig} rows="12" spellcheck="false"></textarea>
      </label>
      <p class="muted">
        Replaces the whole config. Keep secrets out of <code>env:</code> — the
        worker reads them from its Kubernetes Secret.
      </p>
      {#if acpxError}<p class="error">{acpxError}</p>{/if}
      {#if acpxFlash}<p class="ok">{acpxFlash}</p>{/if}
      <div class="actions">
        <button type="submit" class="primary" disabled={acpxBusy}>
          {acpxBusy ? "Saving…" : "Save acpx-config"}
        </button>
      </div>
    </form>

    <form class="card" style="margin-top:1rem" onsubmit={saveWebhook}>
      <h3>Webhook</h3>

      <!-- Live wiring/delivery state: whether the forge is actually delivering
           to us. This is the signal an operator wants ("is the webhook working?")
           and is independent of the per-repo secret override below. -->
      <p class="webhook-state">
        <span class="label">Delivery:</span>
        {#if view.webhook.webhookActive}
          <span class="badge green">Active</span>
          <span class="muted" style="margin-left:0.5rem">
            The forge webhook is wired — issues, CI gates and unblocks react
            immediately.
          </span>
        {:else}
          <span class="badge red">Not active</span>
          <span class="muted" style="margin-left:0.5rem">
            This repo only reacts on the <code>--interval</code> safety-net
            tick.{view.webhook.webhookReason ? ` Reason: ${view.webhook.webhookReason}.` : ""}
          </span>
        {/if}
      </p>

      <!-- Per-repo secret override. Empty is the normal case: the daemon-wide
           default secret is used, so an empty override does NOT mean "no
           webhook" — the Delivery row above is the real state. -->
      <p class="webhook-state">
        <span class="label">Secret override:</span>
        {#if view.webhook.webhookSecretSet}
          <span class="badge green">Set for this repo</span>
        {:else}
          <span class="badge grey">Daemon default</span>
          <span class="muted" style="margin-left:0.5rem">
            No per-repo secret; the daemon-wide default is used.
          </span>
        {/if}
      </p>

      <label class="field">
        {#if view.webhook.webhookSecretSet}
          <span>Replace webhook secret <span class="muted">(≥ 16 chars; leave blank to keep the current one)</span></span>
        {:else}
          <span>Webhook secret <span class="muted">(≥ 16 chars; overrides the daemon default for this repo)</span></span>
        {/if}
        <input
          type="password"
          autocomplete="new-password"
          bind:value={webhookSecret}
          placeholder="•••••••••••••••••••"
        />
      </label>
      {#if webhookError}<p class="error">{webhookError}</p>{/if}
      {#if webhookFlash}<p class="ok">{webhookFlash}</p>{/if}
      <div class="actions">
        <button type="submit" class="primary" disabled={webhookBusy || webhookSecret === ""}>
          {webhookBusy ? "Saving…" : view.webhook.webhookSecretSet ? "Change secret" : "Set secret"}
        </button>
        {#if view.webhook.webhookSecretSet}
          <button type="button" onclick={clearWebhookSecret} disabled={webhookBusy}>
            Clear secret override
          </button>
        {/if}
      </div>
    </form>

    <div class="card danger" style="margin-top:1rem">
      <h3>Danger zone</h3>
      <p class="muted">
        Removing the repo stops the tick engine from processing it. The
        forge-side webhook is decommissioned best-effort; the runtime data on
        the PV is left in place as a harmless orphan.
      </p>
      {#if removeError}<p class="error">{removeError}</p>{/if}
      <div class="actions">
        <button type="button" onclick={() => (showRemove = true)} disabled={removeBusy}>
          Remove repo…
        </button>
      </div>
    </div>
    {:else if tab === "prompts"}
    <div class="card">
      <h3 style="margin:0">Prompts</h3>
      <p class="muted" style="margin:0.25rem 0 0.75rem">
        Each prompt drives one loop label; the tick engine picks up edits on the
        next tick. Built-in names (<code>plan</code>, <code>code</code>) can be
        reset to their embedded default; custom names are removed.
      </p>
      {#if promptsError}<p class="error">{promptsError}</p>{/if}
      {#if promptsFlash}<p class="ok">{promptsFlash}</p>{/if}
      {#if promptsLoading && prompts.length === 0}
        <p class="muted">Loading…</p>
      {:else if prompts.length === 0}
        <p class="muted">No prompts.</p>
      {:else}
        <table>
          <thead>
            <tr>
              <th>Name</th>
              <th>Source</th>
              <th>Input label</th>
              <th></th>
            </tr>
          </thead>
          <tbody>
            {#each prompts as p (p.name)}
              <tr>
                <td>
                  <code>{p.name}</code>
                  {#if p.builtin}
                    <span class="badge grey" style="margin-left:0.5rem">built-in</span>
                  {:else}
                    <span class="badge accent" style="margin-left:0.5rem">override</span>
                  {/if}
                </td>
                <td class="muted" style="word-break:break-all"><code>{p.path}</code></td>
                <td class="muted"><code>{p.inputLabel}</code></td>
                <td>
                  <div class="row" style="gap:0.4rem;justify-content:flex-end">
                    <button type="button" onclick={() => (editingPrompt = p)}>Edit</button>
                    <button type="button" onclick={() => { resetError = null; resetTarget = p; }}>
                      {p.builtin || isBuiltinName(p.name) ? "Reset" : "Delete"}
                    </button>
                  </div>
                </td>
              </tr>
            {/each}
          </tbody>
        </table>
      {/if}
    </div>
    {:else if tab === "workspaces"}
    <Workspaces {repo} />
    {/if}
  {/if}
{/if}

{#if showRemove && view}
  <div class="modal-backdrop" role="dialog" aria-modal="true" aria-label="Confirm remove repo">
    <div class="modal">
      <h3 style="margin-top:0">Remove repo {view.name}?</h3>
      <p>
        This deletes the repo row and every prompt attached to it. The tick
        engine stops processing this repo on the next tick. This cannot be
        undone from the UI.
      </p>
      {#if removeError}<p class="error">{removeError}</p>{/if}
      <div class="actions">
        <button type="button" onclick={() => (showRemove = false)} disabled={removeBusy}>
          Cancel
        </button>
        <button type="button" class="primary" onclick={doRemove} disabled={removeBusy}>
          {removeBusy ? "Removing…" : `Remove ${view.name}`}
        </button>
      </div>
    </div>
  </div>
{/if}

{#if editingPrompt}
  <PromptEditor
    {repo}
    prompt={editingPrompt}
    onsaved={onPromptSaved}
    oncancel={() => (editingPrompt = null)}
  />
{/if}

{#if resetTarget}
  {@const target = resetTarget}
  {@const willReset = isBuiltinName(target.name)}
  <div class="modal-backdrop" role="dialog" aria-modal="true" aria-label={willReset ? "Confirm reset prompt" : "Confirm delete prompt"}>
    <div class="modal">
      <h3 style="margin-top:0">
        {willReset ? "Reset" : "Delete"} prompt <code>{target.name}</code>?
      </h3>
      <p>
        {#if willReset}
          The row will be replaced with the embedded default and marked as
          built-in. Any local edits to this prompt are discarded.
        {:else}
          The row will be removed from the repo. The tick engine stops
          dispatching issues under this prompt on the next tick.
        {/if}
      </p>
      {#if resetError}<p class="error">{resetError}</p>{/if}
      <div class="actions">
        <button type="button" onclick={() => (resetTarget = null)} disabled={resetBusy}>
          Cancel
        </button>
        <button type="button" class="primary" onclick={doReset} disabled={resetBusy}>
          {resetBusy ? "Working…" : willReset ? `Reset ${target.name}` : `Delete ${target.name}`}
        </button>
      </div>
    </div>
  </div>
{/if}

<style>
  .tabs {
    display: flex;
    gap: 0.25rem;
    margin-bottom: 1rem;
    border-bottom: 1px solid var(--border);
  }
  .tab {
    background: transparent;
    border: none;
    border-bottom: 2px solid transparent;
    border-radius: 0;
    color: var(--muted);
    padding: 0.5rem 0.9rem;
  }
  .tab.active {
    color: var(--fg);
    border-bottom-color: var(--accent);
  }
  .tab:hover:not(:disabled):not(.active) {
    color: var(--fg);
  }
  .ok {
    color: var(--green);
  }
  .card.danger {
    border-color: rgba(248, 81, 73, 0.4);
  }
  .card.danger h3 {
    color: var(--red);
  }
  .webhook-state {
    margin: 0.25rem 0;
  }
  .webhook-state .label {
    display: inline-block;
    min-width: 8.5rem;
    color: var(--muted);
  }
</style>
