<script lang="ts">
  import {
    api,
    ApiError,
    type RepoCreate,
    type RepoConfigView,
  } from "../lib/api/client";

  // AddRepo is a modal-style form the repos list opens for a fresh row. Only the
  // fields the operator needs to bootstrap a repo are here — alerts/infra/webhook
  // are configured afterward via the section editors on the detail page. The
  // parent owns the open/close state and navigates on success.
  let {
    oncreated,
    oncancel,
  }: {
    oncreated: (created: RepoConfigView) => void;
    oncancel: () => void;
  } = $props();

  let name = $state("");
  let repoURL = $state("");
  let usernames = $state("");
  let seedDefaultPrompts = $state(true);

  let error = $state<string | null>(null);
  let busy = $state(false);

  // splitCSV mirrors the mirror-in-RepoDetail helper — trim + drop empties so a
  // stray "alice, ,bob" is not persisted with the blank entry.
  function splitCSV(s: string): string[] {
    return s
      .split(",")
      .map((v) => v.trim())
      .filter((v) => v !== "");
  }

  async function onSubmit(e: Event) {
    e.preventDefault();
    error = null;
    if (name.trim() === "") {
      error = "Name is required.";
      return;
    }
    // Send empty alerts/infra sections; the server's ApplyDefaults fills in
    // sensible windows so the operator can tune them later on the detail page.
    const body: RepoCreate = {
      name: name.trim(),
      identity: {
        repoURL: repoURL.trim(),
        usernames: splitCSV(usernames),
        botUsernames: [],
        botUsername: "",
        exclusionLabels: [],
      },
      alerts: {
        idleAlertWindowSeconds: 0,
        stuckAlertWindowSeconds: 0,
        supervisorNotifyURLs: [],
      },
      infra: { workerImage: "", devcontainer: false },
      seedDefaultPrompts,
    };
    busy = true;
    try {
      const created = await api.createRepo(body);
      oncreated(created);
    } catch (err) {
      // The server distinguishes 409 (name in use), 502 (onboarding failed,
      // message includes the actionable step), 400 (validation), 503 (config
      // DB not wired). Surface each verbatim so the operator sees the fix.
      if (err instanceof ApiError) {
        if (err.status === 409) {
          error = `A repo named "${body.name}" already exists.`;
        } else if (err.status === 503 && err.code === "config-db-not-configured") {
          error =
            "Config DB not configured on this server. Start the daemon with --config-db to add repos from the browser.";
        } else {
          // 400 (validation), 502 (onboarding — full verbatim message so the
          // operator sees "… lacks write access to owner/repo — add it as a
          // collaborator with write") and anything else fall through here.
          error = err.message;
        }
      } else {
        error = err instanceof Error ? err.message : String(err);
      }
    } finally {
      busy = false;
    }
  }
</script>

<div class="modal-backdrop" role="dialog" aria-modal="true" aria-label="Add new repo">
  <form class="modal" onsubmit={onSubmit}>
    <h3 style="margin-top:0">Add repo</h3>
    <p class="muted" style="margin:0 0 0.75rem">
      Alerts, infra and the webhook secret are configured afterward on the
      repo's detail page.
    </p>

    <label class="field">
      <span>Name <span class="muted">(primary key; unique)</span></span>
      <input bind:value={name} placeholder="my-repo" autocomplete="off" required />
    </label>
    <label class="field">
      <span>Repo URL</span>
      <input bind:value={repoURL} placeholder="https://github.com/owner/repo" />
    </label>
    <label class="field">
      <span>Usernames <span class="muted">(comma-separated allowlist of human issue authors)</span></span>
      <input bind:value={usernames} placeholder="alice, bob" />
    </label>
    <label class="field row" style="align-items:center;gap:0.5rem">
      <input type="checkbox" style="width:auto" bind:checked={seedDefaultPrompts} />
      <span style="display:inline;margin:0">
        Seed default prompts <span class="muted">(embedded <code>plan</code> and <code>code</code>)</span>
      </span>
    </label>

    {#if error}<p class="error">{error}</p>{/if}

    <div class="actions">
      <button type="button" onclick={oncancel} disabled={busy}>Cancel</button>
      <button type="submit" class="primary" disabled={busy}>
        {busy ? "Creating…" : "Create repo"}
      </button>
    </div>
  </form>
</div>
