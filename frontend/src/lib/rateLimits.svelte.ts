// Shared reactive state for the daemon-wide forge rate-limit cooldowns
// (issue #511). The global banner in App.svelte renders off `rateLimitState`
// and the loop view shows the per-loop entry by filtering on `loop`.
//
// The data is sourced from the daemon's in-memory tracker (served by
// GET /api/v1/rate-limits), which is the whole point of the indicator —
// it has to keep rendering while the forge is unreachable.

import { api, type RateLimitsView } from "./api/client";
import { on } from "./sse";

export const rateLimitState = $state<{
  view: RateLimitsView;
  loaded: boolean;
}>({ view: { active: [] }, loaded: false });

// Refresh once on first import; the SSE `rate-limits` event keeps it in
// sync after that, so the banner clears within one poll interval of the
// daemon noting the cooldown has lifted.
export async function refreshRateLimits() {
  try {
    rateLimitState.view = await api.listRateLimits();
  } catch {
    // Endpoint serves an empty list on a healthy/unwired daemon; a
    // genuine error means the UI itself is down and the banner cannot
    // help. Leave the last-known view in place rather than dropping it.
  } finally {
    rateLimitState.loaded = true;
  }
}

// startRateLimitsSubscription wires the SSE event so the banner reacts
// without polling. Returns the unsubscribe handle so callers can drop it
// when their component unmounts (the App-level subscription never does).
export function startRateLimitsSubscription(): () => void {
  return on("rate-limits", (data) => {
    rateLimitState.view = (data as RateLimitsView) ?? { active: [] };
    rateLimitState.loaded = true;
  });
}

// formatCountdown turns an ISO-8601 reset timestamp into a "Xm Ys" or
// "Xh Ym" string for the banner. Returns "soon" when the reset is in the
// past or unknown — the daemon's poll will refresh us either way.
export function formatCountdown(limitedUntil: string, now: Date): string {
  if (!limitedUntil) return "soon";
  const t = new Date(limitedUntil).getTime();
  if (!isFinite(t)) return "soon";
  const diffMs = t - now.getTime();
  if (diffMs <= 0) return "soon";
  const totalSec = Math.ceil(diffMs / 1000);
  if (totalSec < 60) return `${totalSec}s`;
  const m = Math.floor(totalSec / 60);
  const s = totalSec % 60;
  if (m < 60) return s === 0 ? `${m}m` : `${m}m ${s}s`;
  const h = Math.floor(m / 60);
  const rm = m % 60;
  return rm === 0 ? `${h}h` : `${h}h ${rm}m`;
}
