<script lang="ts">
  // Reusable "Attach files" control (issue #1318): a file-picker button plus a
  // hidden <input type="file">. On each picked file it pre-checks the 5 MB cap,
  // uploads to the loop's attachment endpoint and calls onInsert with the
  // markdown to drop into the composer (image → `![name](url)`, otherwise
  // `[name](url)`). File picker only — no drag-drop or paste. Wired into the
  // new-issue form, the issue comment box and the repo/issue chat composers.
  import { api, ApiError, maxAttachmentBytes } from "./api/client";
  import { attachmentMarkdown } from "./attachments";
  import { forgeConnected } from "./state.svelte";

  let {
    loop,
    onInsert,
    disabled = false,
  }: {
    loop: string;
    onInsert: (snippet: string) => void;
    disabled?: boolean;
  } = $props();

  let input = $state<HTMLInputElement | null>(null);
  let busy = $state(false);
  let error = $state<string | null>(null);

  function pick() {
    error = null;
    if (!forgeConnected()) {
      window.dispatchEvent(new Event("open-forge-connect"));
      return;
    }
    input?.click();
  }

  async function onChange(e: Event) {
    const el = e.currentTarget as HTMLInputElement;
    const files = Array.from(el.files ?? []);
    // Reset immediately so picking the same file again re-fires change.
    el.value = "";
    if (files.length === 0) return;
    busy = true;
    error = null;
    try {
      for (const file of files) {
        if (file.size > maxAttachmentBytes) {
          error = `${file.name} is larger than ${Math.floor(maxAttachmentBytes / (1024 * 1024))} MB.`;
          continue;
        }
        const uploaded = await api.uploadAttachment(loop, file);
        onInsert(attachmentMarkdown(uploaded));
      }
    } catch (err) {
      if (err instanceof ApiError && err.code === "forge-not-connected") {
        window.dispatchEvent(new Event("open-forge-connect"));
      } else {
        error = err instanceof Error ? err.message : String(err);
      }
    } finally {
      busy = false;
    }
  }
</script>

<div class="attach">
  <button type="button" class="attach-btn" onclick={pick} disabled={disabled || busy}>
    {busy ? "Uploading…" : "📎 Attach files"}
  </button>
  <input
    type="file"
    multiple
    bind:this={input}
    onchange={onChange}
    style="display:none"
    aria-hidden="true"
    tabindex="-1"
  />
  {#if error}<span class="attach-error">{error}</span>{/if}
</div>

<style>
  .attach {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    flex-wrap: wrap;
  }
  .attach-btn {
    font-size: 0.9rem;
  }
  .attach-error {
    color: #b00;
    font-size: 0.85rem;
  }
</style>
