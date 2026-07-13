// Shared reactive state for the Claude subscription auth health. The global
// banner in App.svelte renders off `claudeAuthState` and the Reconnect page
// reads/refreshes it. Sourced from GET /api/v1/claude-auth, which reads the
// daemon's $HOME/.claude/.credentials.json — the same token Claude Code uses
// for every agent run. When it expires, every run fails with
// authentication_failed, so surfacing it here is what makes reconnect easy.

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
