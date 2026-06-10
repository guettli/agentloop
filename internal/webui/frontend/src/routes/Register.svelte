<script lang="ts">
  import Layout from "../lib/Layout.svelte";
  import { startRegistration } from "../lib/webauthn";

  // Register form. Ports the inline `<script>` from the old register.html
  // template; the server still rejects bad usernames and duplicates, so
  // the client only needs the happy-path WebAuthn ceremony.
  let username = $state("");
  let displayName = $state("");
  let status = $state<{ kind: string; text: string; html?: string }>({
    kind: "secondary",
    text: "Fill in the form, then click the button.",
  });
  let busy = $state(false);

  async function onClick() {
    const name = username.trim();
    const dn = displayName.trim() || name;
    if (!name) {
      status = { kind: "danger", text: "Username is required." };
      return;
    }
    busy = true;
    status = { kind: "secondary", text: "Requesting challenge…" };
    try {
      await startRegistration(name, dn);
      status = {
        kind: "success",
        text: "",
        html:
          "Passkey registered. An existing operator can approve it from the " +
          "<a href=\"#/admin/passkeys\">Passkeys</a> page, or with " +
          `<code>agentloop passkey approve ${name}</code>.`,
      };
    } catch (e) {
      status = {
        kind: "danger",
        text: `Registration failed: ${e instanceof Error ? e.message : String(e)}`,
      };
    } finally {
      busy = false;
    }
  }
</script>

<Layout title="Register">
  <div class="row justify-content-center">
    <div class="col-md-6">
      <h1 class="mb-3">Register a passkey</h1>
      <p class="text-muted">
        Choose a username and create a passkey. The new passkey will be
        <em>pending</em> until an existing operator approves it — either from
        the
        <a href="#/admin/passkeys">Passkeys</a> admin page in the UI, or with
        <code>agentloop passkey approve &lt;username&gt;</code> on the CLI.
      </p>

      <div class="mb-3">
        <label class="form-label" for="username">Username</label>
        <input
          id="username"
          class="form-control"
          autocomplete="username"
          pattern="[A-Za-z0-9._-]{'{'}1,64{'}'}"
          bind:value={username}
          required
        />
        <div class="form-text">
          Letters, digits, dot, hyphen, underscore. Up to 64 characters.
        </div>
      </div>
      <div class="mb-3">
        <label class="form-label" for="displayName">Display name</label>
        <input
          id="displayName"
          class="form-control"
          autocomplete="name"
          bind:value={displayName}
        />
      </div>

      <div class="alert alert-{status.kind}" role="status">
        {#if status.html}{@html status.html}{:else}{status.text}{/if}
      </div>

      <button
        type="button"
        class="btn btn-primary btn-lg"
        disabled={busy}
        onclick={onClick}
      >
        Create passkey
      </button>

      <p class="mt-4 small text-muted">
        Already have an approved passkey? <a href="#/login">Sign in</a>.
      </p>
    </div>
  </div>
</Layout>
