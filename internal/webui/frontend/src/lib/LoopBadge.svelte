<script lang="ts">
  import type { LoopBadge } from "./api";

  // Single-status badge shown next to a loop name on the dashboard.
  // Precedence (failing > active > idle > stale) is decided by the data
  // layer — this component only renders.
  let { badge }: { badge: LoopBadge } = $props();

  const label = $derived(badge.kind === "stale" ? "stale" : `${badge.count} ${badge.kind}`);
  const title = $derived(
    badge.kind === "failing"
      ? `${badge.count} issue(s) need attention (recent failures or stale locks)`
      : badge.kind === "active"
        ? `${badge.count} agent run(s) in progress`
        : badge.kind === "idle"
          ? `${badge.count} issue(s) healthy; no live runs right now`
          : "No activity in the last 7 days",
  );
</script>

<span class="loop-badge loop-badge-{badge.kind}" {title} aria-label={title}>
  {label}
</span>
