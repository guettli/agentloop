<script lang="ts">
  // Catch-all route. svelte-spa-router renders this when no other route
  // matches; the Go SPA fallback ensures direct URL hits also reach here.
</script>

<section>
  <h1>Not found</h1>
  <p>No SPA route matches this URL.</p>
  <p><a href="#/">&laquo; back to dashboard</a></p>
</section>
