<script lang="ts">
  import { onMount } from "svelte";
  import Layout from "../lib/Layout.svelte";
  import RelativeTime from "../lib/RelativeTime.svelte";
  import { api, ApiError } from "../lib/api";
  import type {
    ApprovedPasskey,
    PendingPasskey,
    TokenView,
    TokenCreated,
  } from "../lib/api";
  import { setFlash } from "../lib/stores";

  // Admin page: pending passkey approval queue, approved users list, and
  // API-token management UI (issue #258). All three operate on the same
  // `/api/v1/passkeys` and `/api/v1/tokens` paths the CLI uses.

  let pending = $state<PendingPasskey[]>([]);
  let users = $state<ApprovedPasskey[]>([]);
  let tokens = $state<TokenView[]>([]);
  let loading = $state(true);

  // Token creation form.
  let newName = $state("");
  let newAct = $state(false);
  let newTtlDays = $state(0);
  let creating = $state(false);
  let justCreated = $state<TokenCreated | null>(null);

  async function reload() {
    try {
      const [p, u, t] = await Promise.all([
        api.pendingPasskeys(),
        api.approvedPasskeys(),
        api.tokens().catch((e) => {
          // The tokens endpoint requires the `manage_tokens` flow which
          // only signed-in operators get; failure here is fine — render
          // an empty list and let the rest of the page work.
          if (e instanceof ApiError && (e.status === 403 || e.status === 404)) {
            return [] as TokenView[];
          }
          throw e;
        }),
      ]);
      pending = p;
      users = u;
      tokens = t;
    } catch (e) {
      if (!(e instanceof ApiError) || e.status !== 401) {
        setFlash(
          "danger",
          `Failed to load admin data: ${e instanceof Error ? e.message : String(e)}`,
        );
      }
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    void reload();
  });

  async function approve(p: PendingPasskey) {
    if (!confirm(`Approve ${p.username} (${p.displayName})?`)) return;
    try {
      await api.approvePasskey(p.username);
      setFlash("success", `Approved ${p.username}.`);
      await reload();
    } catch (e) {
      setFlash(
        "danger",
        `Approve failed: ${e instanceof Error ? e.message : String(e)}`,
      );
    }
  }

  async function reject(p: PendingPasskey) {
    if (
      !confirm(`Reject and delete the registration request from ${p.username}?`)
    )
      return;
    try {
      await api.rejectPasskey(p.username);
      setFlash("info", `Rejected ${p.username}.`);
      await reload();
    } catch (e) {
      setFlash(
        "danger",
        `Reject failed: ${e instanceof Error ? e.message : String(e)}`,
      );
    }
  }

  async function createToken() {
    const name = newName.trim();
    if (!name) return;
    creating = true;
    justCreated = null;
    try {
      const scopes = newAct ? ["read", "act"] as const : ["read"] as const;
      const expiresInSeconds = newTtlDays > 0 ? newTtlDays * 86400 : 0;
      justCreated = await api.createToken({
        name,
        scopes: [...scopes],
        expiresInSeconds,
      });
      newName = "";
      newAct = false;
      newTtlDays = 0;
      await reload();
    } catch (e) {
      setFlash(
        "danger",
        `Create token failed: ${e instanceof Error ? e.message : String(e)}`,
      );
    } finally {
      creating = false;
    }
  }

  async function revokeToken(t: TokenView) {
    if (!confirm(`Revoke token "${t.name}" (${t.id})?`)) return;
    try {
      await api.revokeToken(t.id);
      setFlash("info", `Revoked token ${t.name}.`);
      await reload();
    } catch (e) {
      setFlash(
        "danger",
        `Revoke failed: ${e instanceof Error ? e.message : String(e)}`,
      );
    }
  }

  async function copyPlaintext() {
    if (!justCreated) return;
    try {
      await navigator.clipboard.writeText(justCreated.plaintext);
      setFlash("success", "Token copied to clipboard.");
    } catch {
      setFlash("warning", "Clipboard copy failed — select the text manually.");
    }
  }
</script>

<Layout title="Passkeys">
  <nav aria-label="breadcrumb">
    <ol class="breadcrumb">
      <li class="breadcrumb-item"><a href="#/">Dashboard</a></li>
      <li class="breadcrumb-item active">Passkeys</li>
    </ol>
  </nav>

  <h1 class="mb-3">Passkeys</h1>
  <p class="text-muted">
    Approve or reject passkey registrations from this page. The same actions
    are available on the CLI as
    <code>agentloop passkey approve|reject &lt;username&gt;</code>.
  </p>

  {#if loading}
    <p class="text-muted">Loading…</p>
  {/if}

  <h2 class="h4">Pending registrations</h2>
  {#if pending.length === 0}
    <div class="alert alert-info" role="status">
      <strong>No pending registrations.</strong> When someone registers a
      passkey at <a href="#/register">/register</a> it will appear here for
      your approval.
    </div>
  {:else}
    <div class="table-responsive">
      <table class="table table-sm table-hover align-middle">
        <thead>
          <tr>
            <th>Username</th>
            <th>Display name</th>
            <th>Remote address</th>
            <th>Requested</th>
            <th class="text-end">Action</th>
          </tr>
        </thead>
        <tbody>
          {#each pending as p (p.username)}
            <tr>
              <td><code>{p.username}</code></td>
              <td>{p.displayName}</td>
              <td><code>{p.remoteAddr}</code></td>
              <td><RelativeTime value={p.createdAt} /></td>
              <td class="text-end">
                <button
                  type="button"
                  class="btn btn-sm btn-success me-1"
                  onclick={() => approve(p)}>Approve</button
                >
                <button
                  type="button"
                  class="btn btn-sm btn-outline-danger"
                  onclick={() => reject(p)}>Reject</button
                >
              </td>
            </tr>
          {/each}
        </tbody>
      </table>
    </div>
  {/if}

  <h2 class="h4 mt-4">Approved users</h2>
  {#if users.length === 0}
    <div class="alert alert-secondary" role="status">No approved users yet.</div>
  {:else}
    <div class="table-responsive">
      <table class="table table-sm align-middle">
        <thead>
          <tr>
            <th>Username</th>
            <th>Display name</th>
            <th>Passkeys</th>
            <th>Approved</th>
          </tr>
        </thead>
        <tbody>
          {#each users as u (u.username)}
            <tr>
              <td><code>{u.username}</code></td>
              <td>{u.displayName}</td>
              <td>{u.credentialCount}</td>
              <td><RelativeTime value={u.createdAt} /></td>
            </tr>
          {/each}
        </tbody>
      </table>
    </div>
    <p class="small text-muted">
      Removing an approved user is CLI-only:
      <code>agentloop passkey delete &lt;username&gt;</code>.
    </p>
  {/if}

  <h2 class="h4 mt-5">API tokens</h2>
  <p class="text-muted">
    Mint bearer tokens for CLI / automation clients. Tokens always include the
    <code>read</code> scope; tick the <em>act</em> checkbox to allow mutating
    endpoints. The plaintext is shown <strong>once</strong> at creation — copy
    it now or revoke and create another.
  </p>

  <div class="card mb-3">
    <div class="card-body">
      <div class="row g-2 align-items-end">
        <div class="col-md-5">
          <label class="form-label" for="token-name">Name</label>
          <input
            id="token-name"
            class="form-control"
            placeholder="ci ingest"
            bind:value={newName}
          />
        </div>
        <div class="col-md-3">
          <label class="form-label" for="token-ttl">TTL (days, 0 = never)</label>
          <input
            id="token-ttl"
            type="number"
            min="0"
            class="form-control"
            bind:value={newTtlDays}
          />
        </div>
        <div class="col-md-2 form-check ms-3 mt-3">
          <input
            id="token-act"
            class="form-check-input"
            type="checkbox"
            bind:checked={newAct}
          />
          <label class="form-check-label" for="token-act">Include `act`</label>
        </div>
        <div class="col-md-2">
          <button
            type="button"
            class="btn btn-primary w-100"
            disabled={creating || !newName.trim()}
            onclick={createToken}>Create</button
          >
        </div>
      </div>
    </div>
  </div>

  {#if justCreated}
    <div class="alert alert-success" role="alert">
      <p class="mb-2">
        <strong>Token created.</strong> Copy this now — it will never be shown
        again.
      </p>
      <pre class="bg-light p-2 mb-2">{justCreated.plaintext}</pre>
      <button type="button" class="btn btn-sm btn-outline-secondary" onclick={copyPlaintext}>
        Copy
      </button>
    </div>
  {/if}

  {#if tokens.length === 0}
    <div class="alert alert-secondary" role="status">No tokens yet.</div>
  {:else}
    <div class="table-responsive">
      <table class="table table-sm table-hover align-middle">
        <thead>
          <tr>
            <th>Name</th>
            <th>Username</th>
            <th>Scopes</th>
            <th>Created</th>
            <th>Expires</th>
            <th>Last used</th>
            <th class="text-end">Action</th>
          </tr>
        </thead>
        <tbody>
          {#each tokens as t (t.id)}
            <tr>
              <td>{t.name}</td>
              <td><code>{t.username}</code></td>
              <td>
                {#each t.scopes as s}
                  <span class="badge text-bg-secondary me-1">{s}</span>
                {/each}
              </td>
              <td><RelativeTime value={t.createdAt} /></td>
              <td>
                {#if t.expiresAt}
                  <RelativeTime value={t.expiresAt} />
                {:else}
                  <span class="text-muted">never</span>
                {/if}
              </td>
              <td>
                {#if t.lastUsedAt}
                  <RelativeTime value={t.lastUsedAt} />
                {:else}
                  <span class="text-muted">—</span>
                {/if}
              </td>
              <td class="text-end">
                <button
                  type="button"
                  class="btn btn-sm btn-outline-danger"
                  onclick={() => revokeToken(t)}>Revoke</button
                >
              </td>
            </tr>
          {/each}
        </tbody>
      </table>
    </div>
  {/if}
</Layout>
