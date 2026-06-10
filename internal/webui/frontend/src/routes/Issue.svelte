<script lang="ts">
  // Placeholder issue detail. Mirrors the old /loop/{name}/issue/{id} URL.
  let { params = {} }: { params?: Record<string, string> } = $props();
</script>

<section>
  <p><a href="#/loops/{params.loop ?? ''}">&laquo; back to loop</a></p>
  <h1>Issue #{params.issue ?? "?"}</h1>
  <p>Stub — run list lands in a follow-up #254 sub-issue.</p>
</section>
