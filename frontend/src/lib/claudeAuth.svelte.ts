// Shared reactive state for the Claude subscription auth health. The global
// banner in App.svelte renders off `claudeAuthState` and the Reconnect page
// reads/refreshes it. Sourced from GET /api/v1/claude-auth, which reports the
// credential the fleet actually authenticates with — the same one Claude Code
// uses for every agent run. When it expires, every run fails with
// authentication_failed, so surfacing it here is what makes reconnect easy.
//
// That credential is no longer always $HOME/.claude/.credentials.json: in
// setup-token mode it is an agentloop-managed long-lived token, which the
// daemon reports in `status.mode` (issue #1352). Everything here keys on the
// mode rather than assuming the session file, because the action that fixes a
// broken credential differs between them — and copy that names the wrong flow
// leaves the operator following steps that cannot help.

import { api, type ClaudeAuthStatus } from "./api/client";

export const claudeAuthState = $state<{
  status: ClaudeAuthStatus | null;
  loaded: boolean;
}>({ status: null, loaded: false });

// refreshClaudeAuth pulls the current status. Failures (e.g. the endpoint is
// unreachable) leave the last-known status in place rather than flapping the
// banner — a genuine outage of the UI itself is not something the banner can
// help with.
export async function refreshClaudeAuth(): Promise<void> {
  try {
    claudeAuthState.status = await api.getClaudeAuth();
  } catch {
    // keep last-known
  } finally {
    claudeAuthState.loaded = true;
  }
}

// needsReconnect is true when the token is missing or expired, or when loops
// are parked in an auth hold — the states in which agent runs cannot
// authenticate and the operator must re-auth.
//
// The authHold arm is what catches the case the file-based fields miss: a
// token revoked server-side keeps a future expiresAt on disk, so `connected`
// stays true and `expired` stays false while every run dies with a real 401.
// Before issue #794 the banner stayed hidden in exactly that state — the
// operator could see the auth error on the issue but had no reconnect link.
//
// authHold is only trustworthy because the loop now arms it on a genuine 401
// alone. It used to also arm on acpx's "agent needs reconnect" session banner,
// which is printed on every run and says nothing about the credential, so this
// banner routinely demanded a reconnect for a perfectly good token (#801).
export function needsReconnect(s: ClaudeAuthStatus | null): boolean {
  if (!s) return false;
  return !s.connected || s.expired || s.authHold;
}

// isSetupTokenMode reports whether the fleet is running on the long-lived
// agentloop-managed token rather than the subscription session. The banner and
// the Reconnect page branch their copy on it: in this mode `claude auth login`
// rewrites a file the live token outranks, so an operator who followed the
// reconnect instructions would complete the whole flow and still be parked.
export function isSetupTokenMode(s: ClaudeAuthStatus | null): boolean {
  return s?.mode === "setup-token";
}

// fixActionLabel is the action that repairs the credential currently in use.
// Operator-env mode gets neither: the daemon did not supply that credential and
// cannot replace it, so claiming an action here would be a lie — the worker
// Secret is the only place it can be changed.
export function fixActionLabel(s: ClaudeAuthStatus | null): string {
  if (isSetupTokenMode(s)) return "Rotate token →";
  if (s?.mode === "operator-env") return "Auth details →";
  return "Reconnect Claude →";
}

// expiryIsEstimated is true when the reported expiry is a guess from the
// one-year lifetime rather than a date anyone confirmed. Surfaced wherever the
// date is shown: it is the state in which a fleet can stop dead with no advance
// warning, so the uncertainty has to be visible rather than implied.
export function expiryIsEstimated(s: ClaudeAuthStatus | null): boolean {
  return s?.expiresAtSource === "estimated";
}
