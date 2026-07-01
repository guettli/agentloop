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

// forgeLabelFromRepo maps a loop's repoURL to a concrete forge name so the
// banner can say "GitHub rate-limited" (issue #611) rather than the generic
// "Forge rate-limited". Well-known public hosts are named directly; a host
// containing one of the backend identifiers is assumed to be a self-hosted
// instance of that backend (e.g. github.example.com → GitHub). Unknown or
// malformed URLs fall back to the bare hostname, which is still more
// concrete than "Forge"; a completely unparseable input returns "Forge" so
// the banner stays sensible.
export function forgeLabelFromRepo(repo: string): string {
  if (!repo) return "Forge";
  let host: string;
  try {
    host = new URL(repo).hostname.toLowerCase();
  } catch {
    return "Forge";
  }
  if (!host) return "Forge";
  if (host === "github.com") return "GitHub";
  if (host === "gitlab.com") return "GitLab";
  if (host === "codeberg.org") return "Codeberg";
  if (host === "bitbucket.org") return "Bitbucket";
  if (host.includes("github")) return "GitHub";
  if (host.includes("gitlab")) return "GitLab";
  if (host.includes("forgejo")) return "Forgejo";
  if (host.includes("gitea")) return "Gitea";
  if (host.includes("bitbucket")) return "Bitbucket";
  return host;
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
