<script lang="ts">
  import type { SummaryView } from "./api";

  // The per-loop / aggregated summary row shown on the dashboard and loop
  // pages. Mirrors the old `summary-counts` partial from the htmx UI
  // (templates/dashboard.html) so the data layer's badge logic still
  // drives a single visual.
  let { summary }: { summary: SummaryView } = $props();
</script>

<span
  class="summary-count summary-count-running"
  title="Issues with a live agent right now"
>
  <span class="summary-count-num">{summary.running}</span> running
</span>
<span
  class="summary-count summary-count-awaiting-ci"
  title="Successful runs holding for CI to land"
>
  <span class="summary-count-num">{summary.awaitingCI}</span> awaiting CI
</span>
<span
  class="summary-count summary-count-failed"
  title="Issues whose latest run failed in the last 24 hours"
>
  <span class="summary-count-num">{summary.failed24h}</span> failed (24h)
</span>
<span
  class="summary-count summary-count-done"
  title="Issues whose latest run succeeded"
>
  <span class="summary-count-num">{summary.done}</span> done
</span>
{#if summary.staleLocks > 0}
  <span
    class="summary-count summary-count-stale"
    title="Locks whose owner process is gone — agentloop will reconcile"
  >
    <span class="summary-count-num">{summary.staleLocks}</span> stale locks
  </span>
{/if}
<small class="text-muted ms-auto">{summary.total} issue(s) total</small>
