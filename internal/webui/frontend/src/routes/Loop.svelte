<script lang="ts">
  // Placeholder loop view. The :loop route param mirrors the old
  // /loop/{name} URL the htmx UI exposed (removed in #255).
  let { params = {} }: { params?: Record<string, string> } = $props();
</script>

<section>
  <p><a href="#/">&laquo; back to dashboard</a></p>
  <h1>Loop: {params.loop ?? "?"}</h1>
  <p>Stub — issue list lands in a follow-up #254 sub-issue.</p>
</section>
