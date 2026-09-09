<script lang="ts">
  import { api, ApiError } from "../lib/api/client";
  import { links, navigate } from "../lib/router";
  import AttachmentButton from "../lib/AttachmentButton.svelte";
  import { appendSnippet } from "../lib/attachments";

  // NewIssue is the direct issue-creation form behind the green "New issue"
  // buttons on the per-repo and issue-detail pages (issue #1061). It opens a
  // fresh issue on the loop's forge — labelled loop/plan server-side so the loop
  // picks it up — without routing through the repo chat.
  let { loop }: { loop: string } = $props();

  let title = $state("");
  let body = $state("");
  let error = $state<string | null>(null);
  let busy = $state(false);

  async function onSubmit(e: Event) {
    e.preventDefault();
    error = null;
    if (title.trim() === "") {
      error = "Title is required.";
      return;
    }
    busy = true;
    try {
      const created = await api.createIssue(loop, { title: title.trim(), body });
      navigate(links.issue(loop, created.number));
    } catch (err) {
      if (err instanceof ApiError) {
        error = err.message;
      } else {
        error = err instanceof Error ? err.message : String(err);
      }
    } finally {
      busy = false;
    }
  }
</script>

<div class="crumbs">
  <a href={links.dashboard()}>Dashboard</a> / <a href={links.loop(loop)}>{loop}</a> / new issue
</div>
<h2>{loop} — new issue</h2>

<form class="card" onsubmit={onSubmit}>
  <p class="muted" style="margin:0 0 0.75rem">
    Opens an issue on the forge and labels it <code>loop/plan</code> so the loop
    runs the planning step.
  </p>

  <label class="field">
    <span>Title</span>
    <input bind:value={title} placeholder="What should happen?" autocomplete="off" required />
  </label>

  <label class="field">
    <span>Body <span class="muted">(optional, markdown)</span></span>
    <textarea bind:value={body} rows="10" placeholder="Describe the change…"></textarea>
  </label>

  <div class="attach-row">
    <AttachmentButton {loop} disabled={busy} onInsert={(s) => (body = appendSnippet(body, s))} />
  </div>

  {#if error}<p class="error">{error}</p>{/if}

  <div class="actions">
    <button type="button" onclick={() => navigate(links.loop(loop))} disabled={busy}>Cancel</button>
    <button type="submit" class="success" disabled={busy}>
      {busy ? "Creating…" : "Create issue"}
    </button>
  </div>
</form>

<style>
  .attach-row {
    margin: 0.25rem 0 0.5rem;
  }
</style>
