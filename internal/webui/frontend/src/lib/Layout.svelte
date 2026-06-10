<script lang="ts">
  import { onMount } from "svelte";
  import { api, ApiError } from "./api";
  import { currentUser, flash, clearFlash } from "./stores";
  import type { Snippet } from "svelte";

  // Shared chrome: top navbar with sign-in / sign-out state, optional
  // flash banner, and a footer with the embedded build info. The page
  // body renders inside the `children` snippet so every route gets the
  // same chrome without a wrapping route table.
  let {
    children,
    title = "AgentLoop",
  }: { children?: Snippet; title?: string } = $props();

  let user = $state<string | null>(currentUser.get());
  let flashMsg = $state(flash.get());
  let pendingCount = $state<number | null>(null);

  $effect(() => {
    document.title = `${title} — AgentLoop`;
  });

  onMount(() => {
    const unsubUser = currentUser.subscribe((v) => (user = v));
    const unsubFlash = flash.subscribe((v) => (flashMsg = v));
    // Probe an authenticated read so the navbar can show "Signed in as
    // <name>" without reaching into the cookie (which is HTTP-only). The
    // dashboard endpoint is the cheapest one; a 401 just means the
    // anonymous nav state is correct.
    (async () => {
      try {
        await api.dashboard();
        // We do not get the username back from the cookie API; for now
        // surface a generic placeholder so the "Sign out" / "Passkeys"
        // controls render. A later spec change can echo the username
        // back from a /me endpoint.
        if (user === null) currentUser.set("operator");
      } catch (e) {
        if (e instanceof ApiError && e.status === 401) {
          currentUser.set(null);
        }
      }
      try {
        const pending = await api.pendingPasskeys();
        pendingCount = pending.length;
      } catch {
        pendingCount = null;
      }
    })();
    return () => {
      unsubUser();
      unsubFlash();
    };
  });

  async function logout() {
    try {
      await api.logout();
    } catch {
      /* logout is fire-and-forget; clearing the local user is the user-visible effect. */
    }
    currentUser.set(null);
    window.location.hash = "#/login";
  }
</script>

<nav class="navbar navbar-expand-md navbar-dark bg-dark fixed-top">
  <div class="container-fluid">
    <a class="navbar-brand" href="#/">AgentLoop</a>
    <div class="d-flex align-items-center">
      {#if user}
        <a
          href="#/admin/passkeys"
          class="btn btn-sm btn-outline-light me-2 position-relative"
        >
          Passkeys
          {#if pendingCount !== null && pendingCount > 0}
            <span
              class="badge bg-warning text-dark ms-1"
              title="{pendingCount} pending registration(s) awaiting approval"
            >
              {pendingCount}
            </span>
          {/if}
        </a>
        <span class="navbar-text me-3">Signed in</span>
        <button
          type="button"
          class="btn btn-sm btn-outline-light"
          onclick={logout}>Sign out</button
        >
      {:else}
        <a href="#/login" class="btn btn-sm btn-outline-light me-2">Sign in</a>
        <a href="#/register" class="btn btn-sm btn-light">Register</a>
      {/if}
    </div>
  </div>
</nav>

<main class="container">
  {#if flashMsg}
    <div class="alert alert-{flashMsg.kind} d-flex justify-content-between align-items-center" role="alert">
      <span>{flashMsg.text}</span>
      <button
        type="button"
        class="btn-close ms-3"
        aria-label="Close"
        onclick={() => clearFlash()}
      ></button>
    </div>
  {/if}

  {@render children?.()}
</main>

<footer class="container build-footer mt-5 py-3 border-top">
  <small class="text-muted">
    agentloop — Svelte SPA. The full build banner the htmx UI rendered moves
    into the API once a /me/version endpoint lands.
  </small>
</footer>
