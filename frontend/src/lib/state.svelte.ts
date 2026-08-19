// Shared reactive state (Svelte 5 runes). The signed-in principal and its
// connected forge identity are loaded once at startup and refreshed after a
// connect/disconnect, so every view can gate action buttons on whether a forge
// token is present without re-fetching /me.

import { api, type MeView, type DashboardView } from "./api/client";
import { on } from "./sse";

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

// dashboardState holds the latest DashboardView so any view — the dashboard,
// a repo page, or a breadcrumb badge — reads the live "Waiting for you"
// counts off one shared snapshot instead of each fetching its own (issue
// #1037). Kept fresh by the same `dashboard` SSE event the server already
// publishes on its 5s poll, so the counts update without a dedicated timer.
export const dashboardState = $state<{
  loaded: boolean;
  view: DashboardView | null;
  error: string | null;
}>({ loaded: false, view: null, error: null });

let dashboardSubscribed = false;

// initDashboardStream fetches the dashboard once and — the first time it is
// called — subscribes to the shared `dashboard` SSE event so every later push
// refreshes the store. Idempotent: safe to call from every view's onMount; the
// subscription is installed at most once and lives for the app's lifetime.
export function initDashboardStream() {
  if (!dashboardSubscribed) {
    dashboardSubscribed = true;
    on("dashboard", (data) => {
      dashboardState.view = data as DashboardView;
    });
  }
  void refreshDashboard();
}

export async function refreshDashboard() {
  try {
    dashboardState.view = await api.getDashboard();
    dashboardState.error = null;
  } catch (e) {
    dashboardState.error = e instanceof Error ? e.message : String(e);
  } finally {
    dashboardState.loaded = true;
  }
}
