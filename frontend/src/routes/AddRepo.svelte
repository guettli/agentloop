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
  // The username picker holds three pieces of state: the selection set (keyed
  // by username), the known-usernames the server has returned for the current
  // forge base, and the free-form "extras" the operator has typed in for
  // usernames not yet configured on any repo. Splitting extras from
  // known-selected keeps the checklist stable when the user types a name that
  // later collides with a known entry.
  let selected = $state(new Set<string>());
  let known = $state<string[]>([]);
  let knownForgeBase = $state("");
  let knownLoading = $state(false);
  let knownError = $state<string | null>(null);
  let extraUsername = $state("");
  let extras = $state<string[]>([]);
  let seedDefaultPrompts = $state(true);

  let error = $state<string | null>(null);
  let busy = $state(false);

  // knownFetchToken guards against a slow request landing after the URL has
  // changed again — we only apply results tagged with the latest token.
  let knownFetchToken = 0;

  // forgeBaseFromURL mirrors the server-side derivation so the checklist label
  // reads the same host the API is queried with. Returns "" for an unparseable
  // URL — the picker then hides until the operator types a valid host.
  function forgeBaseFromURL(raw: string): string {
    const trimmed = raw.trim();
    if (trimmed === "") return "";
    try {
      const u = new URL(trimmed);
      if (!u.host) return "";
      return u.host.toLowerCase();
    } catch {
      return "";
    }
  }

  // Reactively refetch the known-usernames when the operator finishes typing a
  // URL that has a parseable host. The token guards against stale responses.
  $effect(() => {
    const base = forgeBaseFromURL(repoURL);
    if (base === "") {
      known = [];
      knownForgeBase = "";
      knownError = null;
      return;
    }
    if (base === knownForgeBase) return;
    knownLoading = true;
    knownError = null;
    const token = ++knownFetchToken;
    api
      .listKnownUsernames(repoURL.trim())
      .then((view) => {
        if (token !== knownFetchToken) return;
        knownForgeBase = view.forgeBase;
        // Merge human + bot lists into one sorted set — the operator picks
        // "who is allowed to open issues here" without caring about the
        // human-vs-bot boundary at add time; that split is editable later on
        // the detail page.
        const merged = new Set<string>([
          ...(view.usernames ?? []),
          ...(view.botUsernames ?? []),
        ]);
        known = [...merged].sort();
      })
      .catch((err) => {
        if (token !== knownFetchToken) return;
        knownError = err instanceof Error ? err.message : String(err);
        known = [];
        knownForgeBase = "";
      })
      .finally(() => {
        if (token !== knownFetchToken) return;
        knownLoading = false;
      });
  });

  function toggle(username: string) {
    if (selected.has(username)) {
      selected.delete(username);
    } else {
      selected.add(username);
    }
    selected = new Set(selected); // trigger reactivity
  }

  // addExtra folds the free-form input into the extras list and immediately
  // ticks it — the operator sees the new row appear checked so it is obvious
  // that submit will include it. Guards against duplicates against both the
  // known list and previous extras so the checklist stays tidy.
  function addExtra() {
    const raw = extraUsername.trim();
    if (raw === "") return;
    if (known.includes(raw) || extras.includes(raw)) {
      // Just tick the existing row rather than duplicating it.
      if (!selected.has(raw)) {
        selected.add(raw);
        selected = new Set(selected);
      }
      extraUsername = "";
      return;
    }
    extras = [...extras, raw];
    selected.add(raw);
    selected = new Set(selected);
    extraUsername = "";
  }

  function removeExtra(username: string) {
    extras = extras.filter((u) => u !== username);
    if (selected.has(username)) {
      selected.delete(username);
      selected = new Set(selected);
    }
  }

  function onExtraKey(e: KeyboardEvent) {
    if (e.key === "Enter") {
      // Prevent form submission from the picker's Enter.
      e.preventDefault();
      addExtra();
    }
  }

  async function onSubmit(e: Event) {
    e.preventDefault();
    error = null;
    if (name.trim() === "") {
      error = "Name is required.";
      return;
    }
    // Fold any un-added extra text into the selection so a distracted operator
    // does not lose the last typed entry.
    if (extraUsername.trim() !== "") {
      addExtra();
    }
    const usernames = [...selected].sort();
    // Send empty alerts/infra sections; the server's ApplyDefaults fills in
    // sensible windows so the operator can tune them later on the detail page.
    const body: RepoCreate = {
      name: name.trim(),
      identity: {
        repoURL: repoURL.trim(),
        usernames,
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

    <fieldset class="field" style="border:1px solid var(--border, #ddd); padding:0.5rem 0.75rem; border-radius:4px">
      <legend style="padding:0 0.25rem">
        Usernames
        {#if knownForgeBase}
          <span class="muted">(known on {knownForgeBase})</span>
        {:else}
          <span class="muted">(allowlist of issue authors)</span>
        {/if}
      </legend>
      <!-- A typo here could be a security hole: someone could later register the
           misspelled login and gain issue-creation access. Preselecting from
           known users keeps that risk visible (issue #885). -->
      {#if knownLoading}
        <p class="muted" style="margin:0.25rem 0">Loading known usernames…</p>
      {:else if knownError}
        <p class="error" style="margin:0.25rem 0">{knownError}</p>
      {:else if known.length === 0 && knownForgeBase !== ""}
        <p class="muted" style="margin:0.25rem 0">
          No usernames are configured yet on any repo for
          <code>{knownForgeBase}</code>. Add one below.
        </p>
      {:else if knownForgeBase === ""}
        <p class="muted" style="margin:0.25rem 0">
          Enter a repo URL above to see usernames already registered for that
          forge.
        </p>
      {/if}
      {#each known as u (u)}
        <label class="row" style="align-items:center;gap:0.5rem;margin:0.15rem 0">
          <input
            type="checkbox"
            style="width:auto"
            checked={selected.has(u)}
            onchange={() => toggle(u)}
          />
          <span style="display:inline;margin:0">{u}</span>
        </label>
      {/each}
      {#each extras as u (u)}
        <label class="row" style="align-items:center;gap:0.5rem;margin:0.15rem 0">
          <input
            type="checkbox"
            style="width:auto"
            checked={selected.has(u)}
            onchange={() => toggle(u)}
          />
          <span style="display:inline;margin:0">{u}</span>
          <button
            type="button"
            class="link"
            aria-label={`Remove ${u}`}
            onclick={() => removeExtra(u)}
            style="margin-left:auto"
          >
            remove
          </button>
        </label>
      {/each}
      <div class="row" style="align-items:center;gap:0.5rem;margin-top:0.5rem">
        <input
          type="text"
          bind:value={extraUsername}
          placeholder="Add another username"
          autocomplete="off"
          onkeydown={onExtraKey}
        />
        <button type="button" onclick={addExtra} disabled={extraUsername.trim() === ""}>
          Add
        </button>
      </div>
    </fieldset>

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
