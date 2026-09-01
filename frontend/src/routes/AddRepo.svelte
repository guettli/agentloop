<script lang="ts">
  import {
    api,
    ApiError,
    type RepoCreate,
    type RepoConfigView,
    type ForgeRepoSummary,
  } from "../lib/api/client";
  import { forgeConnected, meState } from "../lib/state.svelte";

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
  // acpx-config is the per-repo agent config the tick engine parses on every
  // run; a repo without one is rejected on every tick (issue #969). Prefill the
  // built-in default (mirrors config.DefaultAcpxConfigYAML) so the common case
  // is one click; the operator can edit or replace it before creating.
  const DEFAULT_ACPX_CONFIG =
    "agent: claude\nglobalArgs:\n  - --approve-all\n  - --model\n  - opus[1m]\n";
  let acpxConfig = $state(DEFAULT_ACPX_CONFIG);

  let error = $state<string | null>(null);
  let busy = $state(false);

  // "Browse my repos" (issue #1095): when a forge token is connected, the
  // operator can pick a repo from a list instead of pasting the URL. The list
  // is fetched fresh each time the picker opens; picking a row fills the Repo
  // URL field (which auto-derives name + known-usernames as if typed). When no
  // token is connected the button is replaced by a non-blocking hint and the
  // manual add flow keeps working.
  let browsing = $state(false);
  let browseLoading = $state(false);
  let browseError = $state<string | null>(null);
  let browseRepos = $state<ForgeRepoSummary[]>([]);
  let browseFilter = $state("");

  const filteredRepos = $derived.by(() => {
    const q = browseFilter.trim().toLowerCase();
    if (q === "") return browseRepos;
    return browseRepos.filter(
      (r) =>
        r.fullName.toLowerCase().includes(q) ||
        (r.description ?? "").toLowerCase().includes(q),
    );
  });

  async function openBrowse() {
    browsing = true;
    browseError = null;
    browseLoading = true;
    try {
      const view = await api.listMyForgeRepos();
      browseRepos = view.repos;
    } catch (err) {
      if (err instanceof ApiError && err.code === "forge-not-connected") {
        browseError =
          "No forge token is connected — connect one on your profile to browse your repos.";
      } else {
        browseError = err instanceof Error ? err.message : String(err);
      }
    } finally {
      browseLoading = false;
    }
  }

  function pickRepo(repo: ForgeRepoSummary) {
    repoURL = repo.repoURL;
    // Reuse the manual-entry path so the name auto-derives and the
    // known-usernames $effect refetches for the picked repo's forge base.
    onRepoURLInput();
    browsing = false;
    browseFilter = "";
  }

  // Track the last value we auto-derived from the URL so we can keep updating
  // the name field as the operator finishes typing the URL, but leave it alone
  // once they have customised it.
  let lastAutoName = "";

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

  // nameFromURL derives a repo name from a forge URL by taking the final path
  // segment (e.g. "https://github.com/guettli/check-conditions" →
  // "check-conditions"). Falls back to string parsing when the input is not a
  // valid absolute URL yet, so partial input like "github.com/foo/bar" still
  // works while the operator is typing.
  function nameFromURL(raw: string): string {
    const s = raw.trim();
    if (s === "") return "";
    let path = s;
    try {
      path = new URL(s).pathname;
    } catch {
      // Not a full URL — treat the input as a path-ish string.
    }
    const segments = path.split("/").filter((p) => p !== "");
    if (segments.length === 0) return "";
    let last = segments[segments.length - 1];
    if (last.endsWith(".git")) last = last.slice(0, -".git".length);
    return last;
  }

  function onRepoURLInput() {
    const derived = nameFromURL(repoURL);
    // Auto-fill only when the operator has not customised the name — either
    // it is still empty or it still matches the value we last derived.
    if (name === "" || name === lastAutoName) {
      name = derived;
      lastAutoName = derived;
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
      acpxConfig,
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
      <span>Repo URL</span>
      <input bind:value={repoURL} oninput={onRepoURLInput} placeholder="https://github.com/owner/repo" />
    </label>

    {#if forgeConnected()}
      <div class="row" style="align-items:center;gap:0.5rem;margin:-0.25rem 0 0.5rem">
        <button type="button" onclick={openBrowse} disabled={browseLoading}>
          {browseLoading ? "Loading…" : "Browse my repos"}
        </button>
        {#if meState.me?.forge?.login}
          <span class="muted">as {meState.me.forge.login}</span>
        {/if}
      </div>
    {:else if meState.loaded}
      <p class="muted" style="margin:-0.25rem 0 0.5rem">
        <button
          type="button"
          class="link"
          onclick={() => window.dispatchEvent(new Event("open-forge-connect"))}
        >
          Connect a forge token
        </button>
        to browse your repos — you can still add a repo manually below.
      </p>
    {/if}

    {#if browsing}
      <fieldset class="field" style="border:1px solid var(--border, #ddd); padding:0.5rem 0.75rem; border-radius:4px">
        <legend style="padding:0 0.25rem">
          Your repos
          <button
            type="button"
            class="link"
            onclick={() => (browsing = false)}
            style="margin-left:0.5rem"
          >
            close
          </button>
        </legend>
        {#if browseLoading}
          <p class="muted" style="margin:0.25rem 0">Loading your repos…</p>
        {:else if browseError}
          <p class="error" style="margin:0.25rem 0">{browseError}</p>
        {:else if browseRepos.length === 0}
          <p class="muted" style="margin:0.25rem 0">
            No repositories found for this forge account.
          </p>
        {:else}
          <input
            type="text"
            bind:value={browseFilter}
            placeholder="Filter repos…"
            autocomplete="off"
            onkeydown={(e) => {
              if (e.key === "Enter") e.preventDefault();
            }}
            style="margin:0.25rem 0 0.5rem"
          />
          <div style="max-height:14rem; overflow-y:auto">
            {#each filteredRepos as repo (repo.repoURL)}
              <button
                type="button"
                class="row"
                onclick={() => pickRepo(repo)}
                style="align-items:baseline;gap:0.5rem;width:100%;text-align:left;background:none;border:none;padding:0.25rem;cursor:pointer"
              >
                <span style="display:inline;margin:0">{repo.fullName}</span>
                {#if repo.private}<span class="muted">private</span>{/if}
                {#if repo.fork}<span class="muted">fork</span>{/if}
                {#if repo.archived}<span class="muted">archived</span>{/if}
              </button>
            {/each}
            {#if filteredRepos.length === 0}
              <p class="muted" style="margin:0.25rem 0">
                No repos match <code>{browseFilter}</code>.
              </p>
            {/if}
          </div>
        {/if}
      </fieldset>
    {/if}

    <label class="field">
      <span>Name <span class="muted">(primary key; unique — auto-filled from the URL, edit to override)</span></span>
      <input bind:value={name} placeholder="my-repo" autocomplete="off" required />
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
        Use upstream default prompts
        <span class="muted">(<code>plan</code>, <code>code</code>, <code>monitoring-report</code>,
          … — kept in sync with upstream on upgrade unless you edit them)</span>
      </span>
    </label>

    <label class="field">
      <span>
        acpx-config
        <span class="muted">(which agent to run and its flags — the tick engine
          parses this on every run)</span>
      </span>
      <textarea
        bind:value={acpxConfig}
        rows="4"
        spellcheck="false"
        autocomplete="off"
        style="font-family:var(--mono, monospace)"
      ></textarea>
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
