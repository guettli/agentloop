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

// needsReconnect is true when the token is missing or expired — the states in
// which agent runs cannot authenticate and the operator must re-auth.
export function needsReconnect(s: ClaudeAuthStatus | null): boolean {
  if (!s) return false;
  return !s.connected || s.expired;
}
