// Shared reactive state for the "forge token unauthorized / expiring soon"
// banner (issue #973). Mirrors the agentQuotaState pattern: a single global
// reactive $state that App.svelte seeds on mount and refreshes periodically.
// The backend endpoint (/api/v1/forge-auth) is the daemon's summary of the
// shared forge token's health, so this banner appears the moment loops start
// 401ing (or the token nears expiry) and hides again once it recovers.

import { api, type ForgeAuthStatus } from "./api/client";

export const forgeAuthState = $state<{
  status: ForgeAuthStatus | null;
  loaded: boolean;
}>({ status: null, loaded: false });

// refreshForgeAuth pulls the current status. A failure (endpoint down, browser
// offline) leaves the last-known status in place rather than flapping the
// banner — a UI-only outage is not something the banner can help with.
export async function refreshForgeAuth(): Promise<void> {
  try {
    forgeAuthState.status = await api.getForgeAuth();
  } catch {
    // keep last-known
  } finally {
    forgeAuthState.loaded = true;
  }
}
