<script lang="ts">
  // Round "waiting for you" counter rendered next to a breadcrumb (issue
  // #1037): a yellow ball with the count when there is work waiting, a grey
  // ball when the count is zero. `title` describes what the number means on
  // hover.
  let { count, title }: { count: number; title?: string } = $props();
</script>

<span
  class="wait-badge"
  class:has-waiting={count > 0}
  title={title ?? (count > 0 ? `${count} waiting for you` : "nothing waiting for you")}
  aria-label={title ?? (count > 0 ? `${count} waiting for you` : "nothing waiting for you")}
>{count}</span>

<style>
  .wait-badge {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    min-width: 1.25rem;
    height: 1.25rem;
    padding: 0 0.35rem;
    margin-left: 0.35rem;
    border-radius: 999px;
    font-size: 0.75rem;
    font-weight: 700;
    line-height: 1;
    /* Zero-count is a neutral grey ball; a positive count turns yellow so a
       waiting queue stands out at a glance. */
    background: #d0d0d3;
    color: #333;
    vertical-align: middle;
  }
  .wait-badge.has-waiting {
    background: #f2c200;
    color: #3a2f00;
  }
</style>
