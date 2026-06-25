<script lang="ts">
  import {
    api,
    ApiError,
    type PublicKeyCredentialCreationOptionsJSON,
    type PublicKeyCredentialRequestOptionsJSON,
    type PublicKeyCredentialAttestationJSON,
    type PublicKeyCredentialAssertionJSON,
  } from "../lib/api/client";
  import { refreshMe } from "../lib/state.svelte";

  // usernameRe mirrors store.ValidateUsername on the server, so users see the
  // same allowed shape both client- and server-side.
  const usernameRe = /^[a-zA-Z0-9._-]{1,64}$/;

  type Mode = "signin" | "register";
  let mode = $state<Mode>("signin");
  let username = $state("");
  let displayName = $state("");
  let busy = $state(false);
  let error = $state<string | null>(null);
  let pendingFor = $state<string | null>(null);

  const webauthnSupported = typeof window !== "undefined"
    && typeof window.PublicKeyCredential !== "undefined";

  function setMode(next: Mode) {
    mode = next;
    error = null;
  }

  async function signIn() {
    if (!webauthnSupported) {
      error = "This browser does not support WebAuthn / passkeys.";
      return;
    }
    busy = true;
    error = null;
    try {
      const { publicKey } = await api.loginBegin();
      const cred = await navigator.credentials.get({
        publicKey: requestOptionsFromJSON(publicKey),
      }) as PublicKeyCredential | null;
      if (!cred) {
        throw new Error("no credential returned");
      }
      await api.loginFinish(assertionToJSON(cred));
      await refreshMe();
    } catch (e) {
      error = formatError(e);
    } finally {
      busy = false;
    }
  }

  async function register(e: Event) {
    e.preventDefault();
    if (!webauthnSupported) {
      error = "This browser does not support WebAuthn / passkeys.";
      return;
    }
    const name = username.trim();
    if (!usernameRe.test(name)) {
      error = "Username must be 1-64 chars: letters, digits, '.', '_' or '-'.";
      return;
    }
    busy = true;
    error = null;
    try {
      const { publicKey } = await api.registerBegin({
        username: name,
        displayName: displayName.trim(),
      });
      const cred = await navigator.credentials.create({
        publicKey: creationOptionsFromJSON(publicKey),
      }) as PublicKeyCredential | null;
      if (!cred) {
        throw new Error("no credential returned");
      }
      await api.registerFinish(attestationToJSON(cred));
      pendingFor = name;
    } catch (e) {
      error = formatError(e);
    } finally {
      busy = false;
    }
  }

  function backToSignIn() {
    pendingFor = null;
    username = "";
    displayName = "";
    error = null;
    mode = "signin";
  }

  // base64UrlToBuffer / bufferToBase64Url translate between the server's
  // base64url-encoded JSON fields and the ArrayBuffer the WebAuthn API expects.
  function base64UrlToBuffer(s: string): ArrayBuffer {
    const pad = s.length % 4 === 0 ? 0 : 4 - (s.length % 4);
    const b64 = s.replace(/-/g, "+").replace(/_/g, "/") + "=".repeat(pad);
    const bin = atob(b64);
    const buf = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) buf[i] = bin.charCodeAt(i);
    return buf.buffer;
  }

  function bufferToBase64Url(buf: ArrayBuffer): string {
    const bytes = new Uint8Array(buf);
    let bin = "";
    for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
    return btoa(bin).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  }

  function creationOptionsFromJSON(
    opts: PublicKeyCredentialCreationOptionsJSON,
  ): PublicKeyCredentialCreationOptions {
    return {
      ...opts,
      challenge: base64UrlToBuffer(opts.challenge),
      user: { ...opts.user, id: base64UrlToBuffer(opts.user.id) },
      excludeCredentials: opts.excludeCredentials?.map((c) => ({
        ...c,
        id: base64UrlToBuffer(c.id),
        transports: c.transports as AuthenticatorTransport[] | undefined,
      })),
    } as PublicKeyCredentialCreationOptions;
  }

  function requestOptionsFromJSON(
    opts: PublicKeyCredentialRequestOptionsJSON,
  ): PublicKeyCredentialRequestOptions {
    return {
      ...opts,
      challenge: base64UrlToBuffer(opts.challenge),
      allowCredentials: opts.allowCredentials?.map((c) => ({
        ...c,
        id: base64UrlToBuffer(c.id),
        transports: c.transports as AuthenticatorTransport[] | undefined,
      })),
    } as PublicKeyCredentialRequestOptions;
  }

  function attestationToJSON(cred: PublicKeyCredential): PublicKeyCredentialAttestationJSON {
    const resp = cred.response as AuthenticatorAttestationResponse;
    return {
      id: cred.id,
      rawId: bufferToBase64Url(cred.rawId),
      type: "public-key",
      response: {
        clientDataJSON: bufferToBase64Url(resp.clientDataJSON),
        attestationObject: bufferToBase64Url(resp.attestationObject),
      },
      authenticatorAttachment: cred.authenticatorAttachment ?? undefined,
      clientExtensionResults: cred.getClientExtensionResults() as Record<string, unknown>,
    };
  }

  function assertionToJSON(cred: PublicKeyCredential): PublicKeyCredentialAssertionJSON {
    const resp = cred.response as AuthenticatorAssertionResponse;
    return {
      id: cred.id,
      rawId: bufferToBase64Url(cred.rawId),
      type: "public-key",
      response: {
        clientDataJSON: bufferToBase64Url(resp.clientDataJSON),
        authenticatorData: bufferToBase64Url(resp.authenticatorData),
        signature: bufferToBase64Url(resp.signature),
        userHandle: resp.userHandle ? bufferToBase64Url(resp.userHandle) : undefined,
      },
      authenticatorAttachment: cred.authenticatorAttachment ?? undefined,
      clientExtensionResults: cred.getClientExtensionResults() as Record<string, unknown>,
    };
  }

  function formatError(e: unknown): string {
    if (e instanceof ApiError) return e.message;
    if (e instanceof DOMException) {
      if (e.name === "NotAllowedError") {
        return "Passkey prompt was cancelled or timed out.";
      }
      if (e.name === "InvalidStateError") {
        return "This authenticator is already registered.";
      }
      return `${e.name}: ${e.message}`;
    }
    return e instanceof Error ? e.message : String(e);
  }
</script>

<div class="card login-card">
  {#if pendingFor}
    <h3>Registration submitted</h3>
    <p>
      Your passkey for <b>{pendingFor}</b> was created. It cannot sign in yet —
      an operator must approve it on the server:
    </p>
    <pre class="pre">agentloop passkey approve {pendingFor}</pre>
    <p class="muted">
      Once approved, return here and sign in with your passkey.
    </p>
    <div class="actions">
      <button type="button" class="primary" onclick={backToSignIn}>Back to sign in</button>
    </div>
  {:else}
    <div class="tabs">
      <button
        type="button"
        class:active={mode === "signin"}
        onclick={() => setMode("signin")}>Sign in</button>
      <button
        type="button"
        class:active={mode === "register"}
        onclick={() => setMode("register")}>Register</button>
    </div>

    {#if !webauthnSupported}
      <p class="error">This browser does not support WebAuthn / passkeys.</p>
    {/if}

    {#if mode === "signin"}
      <h3>Sign in with a passkey</h3>
      <p class="muted">
        Use the passkey you registered on this device. Your browser will prompt
        you to pick it.
      </p>
      {#if error}<p class="error">{error}</p>{/if}
      <div class="actions">
        <button
          type="button"
          class="primary"
          disabled={busy || !webauthnSupported}
          onclick={signIn}>{busy ? "Signing in…" : "Sign in with passkey"}</button>
      </div>
    {:else}
      <h3>Register a new passkey</h3>
      <p class="muted">
        Pick a username and create a passkey in your browser. An operator must
        approve it (<code>agentloop passkey approve &lt;you&gt;</code>) before
        you can sign in.
      </p>
      <form onsubmit={register}>
        <label class="field">
          <span>Username</span>
          <input
            bind:value={username}
            placeholder="alice"
            autocomplete="username"
            autocapitalize="off"
            spellcheck="false" />
        </label>
        <label class="field">
          <span>Display name <span class="muted">(optional)</span></span>
          <input
            bind:value={displayName}
            placeholder="Alice Example"
            autocomplete="name" />
        </label>
        {#if error}<p class="error">{error}</p>{/if}
        <div class="actions">
          <button
            type="submit"
            class="primary"
            disabled={busy || !webauthnSupported || !username.trim()}>{busy ? "Registering…" : "Create passkey"}</button>
        </div>
      </form>
    {/if}
  {/if}
</div>

<style>
  .login-card {
    max-width: 460px;
    margin: 2rem auto 0;
  }
  .tabs {
    display: flex;
    gap: 0.25rem;
    border-bottom: 1px solid var(--border);
    margin: -0.25rem -0.25rem 1rem;
  }
  .tabs button {
    background: transparent;
    border: 1px solid transparent;
    border-bottom: none;
    border-radius: 6px 6px 0 0;
    color: var(--muted);
    padding: 0.45rem 0.9rem;
  }
  .tabs button.active {
    background: var(--panel-2);
    border-color: var(--border);
    color: var(--fg);
    margin-bottom: -1px;
  }
</style>
