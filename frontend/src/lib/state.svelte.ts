// Shared reactive state (Svelte 5 runes). The signed-in principal and its
// connected forge identity are loaded once at startup and refreshed after a
// connect/disconnect, so every view can gate action buttons on whether a forge
// token is present without re-fetching /me.

import { api, type MeView } from "./api/client";

export const meState = $state<{
  loaded: boolean;
  me: MeView | null;
  error: string | null;
}>({ loaded: false, me: null, error: null });

export async function refreshMe() {
  try {
    meState.me = await api.getMe();
    meState.error = null;
  } catch (e) {
    meState.me = null;
    meState.error = e instanceof Error ? e.message : String(e);
  } finally {
    meState.loaded = true;
  }
}

export function forgeConnected(): boolean {
  return !!meState.me?.forge;
}
