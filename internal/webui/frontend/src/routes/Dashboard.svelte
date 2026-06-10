<script lang="ts">
  // Placeholder dashboard. The real implementation (per-loop summary strip)
  // lands in a follow-up #254 sub-issue; the typed handle below is the
  // proof that the generated v1 client is reachable from the SPA build.
  import type { DashboardView } from "../lib/api";

  let dashboard = $state<DashboardView | null>(null);
</script>

<section>
  <h1>AgentLoop</h1>
  <p>SPA shell — pages are stubs.</p>
  {#if dashboard}
    <p>Loaded {Object.keys(dashboard.perLoop).length} loops.</p>
  {/if}
  <ul>
    <li><a href="#/loops/demo">demo loop</a></li>
    <li><a href="#/admin/passkeys">admin / passkeys</a></li>
    <li><a href="#/login">login</a></li>
    <li><a href="#/register">register</a></li>
  </ul>
</section>
