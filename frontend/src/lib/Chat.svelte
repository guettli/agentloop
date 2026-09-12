<script lang="ts">
  // Private per-issue chat thread (issue #851). Bodies are rendered through
  // renderMarkdown so a user or agent message is never emitted as raw HTML.
  //
  // The composer is deliberately hidden when the daemon has nowhere to route
  // the message (issue #901): no messages yet AND no parked prompt AND no
  // live run. In that state the backend rejects the send with 409
  // `chat-idle`, so surfacing the textarea would only invite an action the
  // API would reject.
  import { onMount, tick } from "svelte";
  import {
    api,
    ApiError,
    type ChatView,
    type ChatMessageView,
  } from "./api/client";
  import { on, type ChatChanged } from "./sse";
  import { forgeConnected, meState } from "./state.svelte";
  import { renderMarkdown } from "./markdown";
  import AttachmentButton from "./AttachmentButton.svelte";
  import { appendSnippet } from "./attachments";

  let {
    loop,
    number,
    running = false,
    parked = false,
  }: { loop: string; number: number; running?: boolean; parked?: boolean } =
    $props();

  let thread = $state<ChatView | null>(null);
  let error = $state<string | null>(null);
  let text = $state("");
  let busy = $state(false);
  let scroller = $state<HTMLDivElement | null>(null);

  const placeholder = $derived(
    meState.me?.forge?.login
      ? `Reply to the agent as @${meState.me.forge.login}…`
      : "Reply to the agent…",
  );

  async function load() {
    try {
      thread = await api.getChat(loop, number);
      error = null;
      await tick();
      scrollToBottom();
    } catch (e) {
      // A never-touched issue has no meta dir yet, which is normal —
      // treat 404 as "no thread yet" rather than a hard error.
      if (e instanceof ApiError && e.status === 404) {
        thread = {
          loop,
          number,
          thread: {
            createdAt: new Date(0).toISOString(),
            lastActiveAt: new Date(0).toISOString(),
            deliveredSeq: 0,
          },
          messages: [],
        };
        error = null;
        return;
      }
      error = e instanceof Error ? e.message : String(e);
    }
  }

  function scrollToBottom() {
    if (scroller) scroller.scrollTop = scroller.scrollHeight;
  }

  $effect(() => {
    void loop;
    void number;
    load();
  });

  onMount(() => {
    const off = on("chat", (data) => {
      const c = data as ChatChanged;
      if (c && c.loop === loop && c.number === number) load();
    });
    return off;
  });

  async function send() {
    if (!text.trim()) return;
    if (!forgeConnected()) {
      window.dispatchEvent(new Event("open-forge-connect"));
      return;
    }
    busy = true;
    error = null;
    try {
      await api.postChatMessage(loop, number, text);
      text = "";
      await load();
    } catch (e) {
      if (e instanceof ApiError && e.code === "forge-not-connected") {
        window.dispatchEvent(new Event("open-forge-connect"));
      } else if (e instanceof ApiError && e.code === "chat-idle") {
        // Race: the parked prompt landed on a done label between render
        // and click, or the agent finished mid-turn. Surface a hint that
        // points at the Feedback box rather than the raw server message.
        error =
          "The agent hasn't asked a question here. Post a public comment via Feedback below.";
      } else {
        error = e instanceof Error ? e.message : String(e);
      }
    } finally {
      busy = false;
    }
  }

  function roleClass(m: ChatMessageView): string {
    switch (m.role) {
      case "user":
        return "msg user";
      case "agent":
        return "msg agent";
      default:
        return "msg system";
    }
  }

  function fmtTime(t: string): string {
    const d = new Date(t);
    if (Number.isNaN(d.getTime())) return "";
    // Deliberately drop the year and seconds — a chat timestamp only needs
    // the day and the time of day to be useful (issue #1041).
    return d.toLocaleString(undefined, {
      month: "short",
      day: "numeric",
      hour: "2-digit",
      minute: "2-digit",
    });
  }

  let hasMessages = $derived(!!thread && thread.messages.length > 0);
  // The composer is only useful when the daemon can actually route the
  // message: an agent is parked waiting for a reply, a run is live (message
  // gets folded into the next prompt), or the thread already has history
  // the user may want to continue. Anything else is a UI-invited no-op —
  // and the backend enforces the same rule with 409 `chat-idle`.
  let showComposer = $derived(parked || running || hasMessages);
  // A reply during a live agent run isn't wasted — buildChatSection folds
  // undelivered messages into the next prompt — but it's not the parked
  // flow the user probably expects, so hint at what will happen.
  let showLateReplyHint = $derived(hasMessages && !parked && !running);
  let stateLabel = $derived(
    running
      ? "agent is working…"
      : parked
        ? "waiting for you"
        : (thread && thread.messages.length > 0 && thread.messages.at(-1)!.role === "agent")
          ? "waiting for you"
          : "idle",
  );
</script>

<div class="chat">
  <div class="chat-header">
    <span class="pill">💬 {stateLabel}</span>
  </div>

  {#if error}
    <p class="error">{error}</p>
  {/if}

  {#if hasMessages}
    <div class="scroller" bind:this={scroller}>
      {#each thread!.messages as m (m.seq)}
        <div class={roleClass(m)}>
          <div class="meta">
            <strong>{m.role === "user" ? (m.author ? "@" + m.author : "you") : m.role}</strong>
            <span class="muted">· {fmtTime(m.time)}</span>
            {#if m.seq > thread!.thread.deliveredSeq}
              <span class="badge undelivered" title="Not yet folded into an agent prompt">pending</span>
            {/if}
          </div>
          <div class="body">{@html renderMarkdown(m.text)}</div>
        </div>
      {/each}
    </div>
  {/if}

  {#if showComposer}
    {#if showLateReplyHint}
      <p class="muted hint">
        The agent isn't parked here right now — your reply will be picked up on its next run.
      </p>
    {/if}
    <div class="composer">
      <textarea
        aria-label="Chat message"
        bind:value={text}
        placeholder={placeholder}
        disabled={busy}
        rows="3"
      ></textarea>
      <div class="actions">
        <AttachmentButton {loop} disabled={busy} onInsert={(s) => (text = appendSnippet(text, s))} />
        <button class="primary" onclick={send} disabled={busy || !text.trim()}>
          {busy ? "Sending…" : "Send"}
        </button>
      </div>
    </div>
  {:else}
    <p class="muted empty">
      The agent hasn't parked a question here yet. When it does, you'll be able to answer privately from this screen.
    </p>
  {/if}
</div>

<style>
  .chat {
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
    min-height: 200px;
    border-left: 3px solid #b6d1ff;
    padding-left: 0.6rem;
  }
  .chat-header {
    display: flex;
    justify-content: space-between;
    align-items: center;
  }
  .pill {
    background: #eef;
    border-radius: 999px;
    padding: 0.1rem 0.6rem;
    font-size: 0.85rem;
    color: #345;
  }
  .scroller {
    flex: 1 1 auto;
    max-height: 60vh;
    overflow-y: auto;
    padding: 0.25rem 0.1rem;
    display: flex;
    flex-direction: column;
    gap: 0.6rem;
  }
  .empty {
    padding: 1rem;
    text-align: center;
  }
  .hint {
    font-size: 0.85rem;
    margin: 0;
  }
  .msg {
    padding: 0.55rem 0.75rem;
    border-radius: 0.55rem;
    max-width: 80%;
    line-height: 1.35;
    white-space: pre-wrap;
  }
  .msg .meta {
    font-size: 0.85rem;
    margin-bottom: 0.25rem;
    display: flex;
    gap: 0.35rem;
    align-items: center;
  }
  .msg.user {
    background: rgba(79, 140, 255, 0.15);
    align-self: flex-end;
  }
  .msg.agent {
    background: var(--panel-2);
    align-self: flex-start;
  }
  .msg.system {
    background: transparent;
    align-self: center;
    color: var(--muted);
    font-style: italic;
    max-width: 100%;
    text-align: center;
  }
  .undelivered {
    background: #ffe58a;
    color: #663f00;
    border-radius: 999px;
    padding: 0 0.4rem;
    font-size: 0.75rem;
  }
  .composer {
    display: flex;
    flex-direction: column;
    gap: 0.35rem;
    border-top: 1px solid var(--border);
    padding-top: 0.5rem;
  }
  .composer textarea {
    width: 100%;
    box-sizing: border-box;
    resize: vertical;
    font-family: inherit;
    padding: 0.4rem 0.5rem;
  }
  .composer .actions {
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 0.5rem;
  }
  .error {
    color: #b00;
    font-size: 0.9rem;
  }

  /* Mobile: sticky composer, full-height thread. First @media in the SPA. */
  @media (max-width: 640px) {
    .chat {
      min-height: 40vh;
    }
    .scroller {
      max-height: none;
      min-height: 40vh;
    }
    .composer {
      position: sticky;
      bottom: 0;
      background: var(--bg);
      padding-bottom: env(safe-area-inset-bottom, 0.5rem);
    }
    .msg {
      max-width: 92%;
    }
  }
</style>
