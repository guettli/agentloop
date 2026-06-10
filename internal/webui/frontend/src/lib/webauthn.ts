// Base64URL <-> bytes helpers ported from the registration/login script
// the old htmx templates inlined (templates/register.html,
// templates/login.html). The bytes the browser hands back from
// `navigator.credentials.{create,get}` are ArrayBuffers; the server
// expects standard-but-URL-safe base64.

function b64UrlToBytes(s: string): Uint8Array {
  let p = s.replace(/-/g, "+").replace(/_/g, "/");
  while (p.length % 4) p += "=";
  const bin = atob(p);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

function bytesToB64Url(buf: ArrayBuffer): string {
  const bytes = new Uint8Array(buf);
  let bin = "";
  for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
  return btoa(bin)
    .replace(/\+/g, "-")
    .replace(/\//g, "_")
    .replace(/=+$/, "");
}

interface CredentialOptions {
  publicKey: {
    challenge: string;
    user?: { id: string };
    allowCredentials?: { id: string; [k: string]: unknown }[];
    excludeCredentials?: { id: string; [k: string]: unknown }[];
    [k: string]: unknown;
  };
}

// The registration ceremony. Resolves with the JSON payload that the
// server's /auth/register/finish handler expects.
export async function startRegistration(
  username: string,
  displayName: string,
): Promise<{ status: string }> {
  const begin = await fetch("/auth/register/begin", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ username, displayName }),
  });
  if (!begin.ok) throw new Error(await begin.text());
  const opts = (await begin.json()) as CredentialOptions;
  const c = opts.publicKey;
  const create = {
    ...c,
    challenge: b64UrlToBytes(c.challenge as string),
    user: c.user
      ? { ...c.user, id: b64UrlToBytes(c.user.id) }
      : (c.user as unknown as PublicKeyCredentialCreationOptions["user"]),
    excludeCredentials: c.excludeCredentials?.map((x) => ({
      ...x,
      id: b64UrlToBytes(x.id),
    })),
  } as unknown as PublicKeyCredentialCreationOptions;
  const cred = (await navigator.credentials.create({
    publicKey: create,
  })) as PublicKeyCredential | null;
  if (!cred) throw new Error("no credential returned");
  const att = cred.response as AuthenticatorAttestationResponse;
  const payload = {
    id: cred.id,
    rawId: bytesToB64Url(cred.rawId),
    type: cred.type,
    response: {
      clientDataJSON: bytesToB64Url(att.clientDataJSON),
      attestationObject: bytesToB64Url(att.attestationObject),
    },
  };
  const finish = await fetch("/auth/register/finish", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(payload),
  });
  if (!finish.ok) throw new Error(await finish.text());
  return (await finish.json()) as { status: string };
}

// The login ceremony. Returns successfully when the server has set the
// session cookie; the caller should navigate to the dashboard next.
export async function startLogin(): Promise<{ status: string }> {
  const begin = await fetch("/auth/login/begin", { method: "POST" });
  if (!begin.ok) throw new Error(await begin.text());
  const opts = (await begin.json()) as CredentialOptions;
  const c = opts.publicKey;
  const get = {
    ...c,
    challenge: b64UrlToBytes(c.challenge as string),
    allowCredentials: c.allowCredentials?.map((x) => ({
      ...x,
      id: b64UrlToBytes(x.id),
    })),
  } as unknown as PublicKeyCredentialRequestOptions;
  const cred = (await navigator.credentials.get({
    publicKey: get,
  })) as PublicKeyCredential | null;
  if (!cred) throw new Error("no credential returned");
  const ass = cred.response as AuthenticatorAssertionResponse;
  const payload = {
    id: cred.id,
    rawId: bytesToB64Url(cred.rawId),
    type: cred.type,
    response: {
      clientDataJSON: bytesToB64Url(ass.clientDataJSON),
      authenticatorData: bytesToB64Url(ass.authenticatorData),
      signature: bytesToB64Url(ass.signature),
      userHandle: ass.userHandle ? bytesToB64Url(ass.userHandle) : null,
    },
  };
  const finish = await fetch("/auth/login/finish", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(payload),
  });
  if (!finish.ok) throw new Error(await finish.text());
  return (await finish.json()) as { status: string };
}
