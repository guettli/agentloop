<script lang="ts">
  // Placeholder run detail. Mirrors the old
  // /loop/{name}/issue/{id}/run/{run} URL.
  let { params = {} }: { params?: Record<string, string> } = $props();
</script>

<section>
  <p>
    <a href="#/loops/{params.loop ?? ''}/issues/{params.issue ?? ''}">
      &laquo; back to issue
    </a>
  </p>
  <h1>Run {params.run ?? "?"}</h1>
  <p>Stub — run output viewer lands in a follow-up #254 sub-issue.</p>
</section>
