// Shared reactive state for the "review lane parked" banner. Mirrors the
// agentQuotaState pattern: a single global reactive $state that App.svelte
// seeds on mount and refreshes periodically. The backend endpoint
// (/api/v1/review-holds) is the daemon's summary of loops whose reviewing
// agent cannot start, so this banner appears the moment a lane parks and hides
// again once a review run succeeds and the hold clears.
//
// Why it needs its own banner: a parked review lane escalates NOTHING to
// NeedSupervisor (by design — one fleet-level fault, not one escalation per
// issue), so unlike a coding failure there is no issue for an operator to
// notice. Without this the only signals are a WARN log line and the
// agentloop_reviewer_hold metric.

import { api, type ReviewHoldStatus } from "./api/client";

export const reviewHoldState = $state<{
  status: ReviewHoldStatus | null;
  loaded: boolean;
}>({ status: null, loaded: false });

// refreshReviewHolds pulls the current status. A failure (endpoint down,
// browser offline) leaves the last-known status in place rather than flapping
// the banner — a UI-only outage is not something the banner can help with.
export async function refreshReviewHolds(): Promise<void> {
  try {
    reviewHoldState.status = await api.getReviewHolds();
  } catch {
    // keep last-known
  } finally {
    reviewHoldState.loaded = true;
  }
}
