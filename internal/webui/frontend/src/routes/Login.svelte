<script lang="ts">
  import Layout from "../lib/Layout.svelte";
  import { startLogin } from "../lib/webauthn";
  import { currentUser } from "../lib/stores";

  // Login form. Ports the inline `<script>` from the old login.html
  // template against the same `/auth/login/{begin,finish}` endpoints —
  // the SPA simply navigates to `#/` on success.
  let status = $state<{ kind: string; text: string }>({
    kind: "secondary",
    text: "Click the button and choose a passkey when your browser prompts.",
  });
  let busy = $state(false);

  async function onClick() {
    busy = true;
    status = { kind: "secondary", text: "Requesting challenge…" };
    try {
      await startLogin();
      status = { kind: "success", text: "Signed in. Redirecting…" };
      currentUser.set("operator");
      window.location.hash = "#/";
    } catch (e) {
      status = {
        kind: "danger",
        text: `Sign-in failed: ${e instanceof Error ? e.message : String(e)}`,
      };
    } finally {
      busy = false;
    }
  }
</script>

<Layout title="Sign in">
  <div class="row justify-content-center">
    <div class="col-md-6">
      <h1 class="mb-3">Sign in</h1>
      <p class="text-muted">Sign in with a previously approved passkey.</p>

      <div class="alert alert-{status.kind}" role="status">{status.text}</div>

      <button
        type="button"
        class="btn btn-primary btn-lg"
        disabled={busy}
        onclick={onClick}
      >
        Sign in with passkey
      </button>

      <p class="mt-4 small text-muted">
        No passkey yet? <a href="#/register">Register one</a>. The operator
        must approve it with
        <code>agentloop passkey approve &lt;username&gt;</code> before you can
        sign in.
      </p>
    </div>
  </div>
</Layout>
