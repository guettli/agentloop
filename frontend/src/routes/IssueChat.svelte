<script lang="ts">
  // Full-screen chat route for phones. Same Chat.svelte component the
  // IssueDetail card uses, plus a "back to issue" link. Issue #851.
  import { onMount } from "svelte";
  import { api, type IssueDetail } from "../lib/api/client";
  import { links } from "../lib/router";
  import Chat from "../lib/Chat.svelte";

  let { loop, number }: { loop: string; number: number } = $props();

  let issue = $state<IssueDetail | null>(null);
  let error = $state<string | null>(null);

  async function load() {
    try {
      issue = await api.getIssue(loop, number);
      error = null;
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    }
  }

  onMount(() => {
    load();
  });

  let running = $derived(!!issue && issue.issue.hasLock && issue.issue.lockLive);
  // Same parked-label check as IssueDetail so the composer reflects the
  // agent's actual state on the phone-friendly full-screen route too.
  let parked = $derived(
    !!issue && (issue.issue.labels ?? []).some((l) => l.startsWith("loop/") && l.endsWith("-waiting")),
  );
</script>

<section class="chat-page">
  <header class="chat-page-header">
    <a class="back" href={links.issue(loop, number)}>← Back to #{number}</a>
    {#if issue}
      <h2 title={issue.issue.title}>{issue.issue.title}</h2>
    {:else}
      <h2>#{number}</h2>
    {/if}
  </header>
  {#if error}
    <p class="error">{error}</p>
  {/if}
  <Chat {loop} {number} {running} {parked} />
</section>

<style>
  .chat-page {
    max-width: 800px;
    margin: 0 auto;
    padding: 0.5rem 1rem 1rem;
    display: flex;
    flex-direction: column;
    gap: 0.75rem;
    min-height: calc(100vh - 4rem);
  }
  .chat-page-header {
    display: flex;
    flex-direction: column;
    gap: 0.25rem;
  }
  .chat-page-header h2 {
    margin: 0;
    font-size: 1.2rem;
    line-height: 1.2;
  }
  .back {
    font-size: 0.9rem;
  }
  .error {
    color: #b00;
  }

  @media (max-width: 640px) {
    .chat-page {
      padding: 0.5rem;
      gap: 0.5rem;
    }
    .chat-page-header h2 {
      font-size: 1rem;
    }
  }
</style>
