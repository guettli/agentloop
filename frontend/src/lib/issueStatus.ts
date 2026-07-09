// Shared "which coloured badge and label describe this issue right now?"
// helper. Extracted so the per-loop issue list and the cross-loop "last
// issues" strip on the dashboard (issue #755) render the same badge for the
// same wait-state — the backend's ClassifyWait already ensures the two
// endpoints agree on the bucket; this helper is the client-side translation
// to the visible chip.

// Minimal subset of IssueView + RecentIssueRow the badge needs, so both
// callers can pass their own row shape without a copy step.
export type IssueStatusInput = {
  blockedReason?: string;
  blockedDetail?: string;
  stub?: boolean;
  waitState?: string;
};

export type IssueStatus = {
  label: string;
  cls: string;
  detail?: string;
};

export function statusOf(iv: IssueStatusInput): IssueStatus {
  if (iv.blockedReason) {
    return { label: iv.blockedReason, cls: "amber", detail: iv.blockedDetail };
  }
  if (iv.stub) return { label: "pending", cls: "amber" };
  switch (iv.waitState) {
    case "running":
      return { label: "running", cls: "accent" };
    case "stale":
      return { label: "stale lock", cls: "red" };
    case "failed":
      return { label: "failed", cls: "red" };
    case "ci":
      return { label: "waiting for CI", cls: "amber" };
    case "human":
      return { label: "waiting for human", cls: "green" };
    case "agent":
      return { label: "waiting for agent", cls: "grey" };
  }
  return { label: "idle", cls: "grey" };
}
