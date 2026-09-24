// Shared reactive state for the Gemini API-key auth health. The Reconnect page
// reads/refreshes it. Sourced from GET /api/v1/gemini-auth, which reports
// whether the daemon has a GEMINI_API_KEY stored in ~/.gemini/.env — the key
// the Gemini CLI (agent: gemini) reads for every run. Without it, gemini runs
// fail to authenticate.
//
// Unlike Claude's token, an API key does not expire, so there is no
// "expired"/"authHold" nuance here — the only states are connected or not.

import { api, type GeminiAuthStatus } from "./api/client";

export const geminiAuthState = $state<{
  status: GeminiAuthStatus | null;
  loaded: boolean;
}>({ status: null, loaded: false });

// refreshGeminiAuth pulls the current status. Failures leave the last-known
// status in place rather than flapping the UI.
export async function refreshGeminiAuth(): Promise<void> {
  try {
    geminiAuthState.status = await api.getGeminiAuth();
  } catch {
    // keep last-known
  } finally {
    geminiAuthState.loaded = true;
  }
}
