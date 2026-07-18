// Shared reactive state for the "agent hit the Anthropic quota" banner
// (issue #909). Mirrors the claudeAuthState pattern: a single global reactive
// $state that App.svelte seeds on mount and refreshes periodically. The
// backend endpoint (/api/v1/agent-quota) is the daemon's summary of loops
// parked in a rate-limit cooldown, so this banner appears the moment any loop
// hits the limit and hides again when every cooldown has cleared.

import { api, type AgentQuotaStatus } from "./api/client";

export const agentQuotaState = $state<{
  status: AgentQuotaStatus | null;
  loaded: boolean;
}>({ status: null, loaded: false });

// refreshAgentQuota pulls the current status. A failure (endpoint down,
// browser offline) leaves the last-known status in place rather than flapping
// the banner — a UI-only outage is not something the banner can help with,
// and the loop's per-issue "hit the API rate limit" comment still stands.
export async function refreshAgentQuota(): Promise<void> {
  try {
    agentQuotaState.status = await api.getAgentQuota();
  } catch {
    // keep last-known
  } finally {
    agentQuotaState.loaded = true;
  }
}
