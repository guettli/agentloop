<script lang="ts">
  // Repo-scoped chat (issue #1023): a private conversation attached to the
  // repository rather than to a forge issue. The agent answers read-only
  // questions about the code (issue #1040); it never pushes a branch, opens a
  // PR or touches the tracker.
  //
  // With no chatId the page shows a "new chat" composer plus the list of
  // existing repo chats to resume. With a chatId it shows that thread and a
  // message composer. Bodies are rendered through renderMarkdown so a message
  // is never emitted as raw HTML.
  //
  // The agent's reply lands on the server a tick after the message is sent, so
  // the open thread polls from a since=<lastSeq> cursor and appends whatever is
  // new — that is what makes the agent's answer appear without a manual reload.
  import { tick } from "svelte";
  import {
    api,
    ApiError,
    type RepoChatView,
    type RepoChatSummary,
    type ChatMessageView,
  } from "../lib/api/client";
  import { links, navigate } from "../lib/router";
  import { forgeConnected, meState } from "../lib/state.svelte";
  import { renderMarkdown } from "../lib/markdown";

  let { repo, chatId }: { repo: string; chatId?: string } = $props();

  let thread = $state<RepoChatView | null>(null);
  let chats = $state<RepoChatSummary[]>([]);
  let error = $state<string | null>(null);
  let text = $state("");
  let busy = $state(false);
  let scroller = $state<HTMLDivElement | null>(null);

  const placeholder = $derived(
    meState.me?.forge?.login
      ? `Message the agent as @${meState.me.forge.login}…`
      : "Message the agent…",
  );

  // The agent owes a reply whenever the tail of the thread is a human message:
  // the run is either queued or in flight. Drives the "thinking" indicator.
  const awaitingReply = $derived(
    thread && thread.messages.length > 0
      ? thread.messages[thread.messages.length - 1].role === "user"
      : false,
  );

  function scrollToBottom() {
    if (scroller) scroller.scrollTop = scroller.scrollHeight;
  }

  async function loadThread(id: string) {
    try {
      thread = await api.getRepoChat(repo, id);
      error = null;
      await tick();
      scrollToBottom();
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    }
  }

  async function loadList() {
    try {
      chats = (await api.listRepoChats(repo)).chats;
      error = null;
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    }
  }

  // pollThread tails the thread from the last seq we hold and appends whatever
  // is new — the agent's reply arrives a tick after the message is sent, so
  // this is what surfaces it without a manual reload. A since=<lastSeq> cursor
  // keeps the payload to just the new messages; the returned view still carries
  // the (possibly freshly agent-generated) title, so it is always adopted.
  async function pollThread(id: string) {
    if (!thread || id !== chatId) return;
    const msgs = thread.messages;
    const since = msgs.length > 0 ? msgs[msgs.length - 1].seq : 0;
    try {
      const tail = await api.getRepoChat(repo, id, { since });
      if (id !== chatId || !thread) return; // route changed mid-request
      // Merge against the current thread (a send() may have reloaded it while
      // this request was in flight) and drop any seq we already hold.
      const known = new Set(thread.messages.map((m) => m.seq));
      const fresh = tail.messages.filter((m) => !known.has(m.seq));
      thread = { ...tail, messages: [...thread.messages, ...fresh] };
      error = null;
      if (fresh.length > 0) {
        await tick();
        scrollToBottom();
      }
    } catch {
      // A transient poll failure keeps the thread we already have on screen.
    }
  }

  // Re-run whenever the route (repo / chatId) changes.
  $effect(() => {
    void repo;
    if (chatId) {
      thread = null;
      const id = chatId;
      loadThread(id);
      const timer = setInterval(() => pollThread(id), 3000);
      return () => clearInterval(timer);
    }
    thread = null;
    loadList();
  });

  async function startChat() {
    if (!forgeConnected()) {
      window.dispatchEvent(new Event("open-forge-connect"));
      return;
    }
    busy = true;
    error = null;
    try {
      const created = await api.createRepoChat(repo);
      navigate(links.repoChat(repo, created.chatId));
    } catch (e) {
      if (e instanceof ApiError && e.code === "forge-not-connected") {
        window.dispatchEvent(new Event("open-forge-connect"));
      } else {
        error = e instanceof Error ? e.message : String(e);
      }
    } finally {
      busy = false;
    }
  }

  async function send() {
    if (!text.trim() || !chatId) return;
    if (!forgeConnected()) {
      window.dispatchEvent(new Event("open-forge-connect"));
      return;
    }
    busy = true;
    error = null;
    try {
      await api.postRepoChatMessage(repo, chatId, text);
      text = "";
      await loadThread(chatId);
    } catch (e) {
      if (e instanceof ApiError && e.code === "forge-not-connected") {
        window.dispatchEvent(new Event("open-forge-connect"));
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

  function chatLabel(c: RepoChatSummary): string {
    return c.title || `Chat ${c.chatId}`;
  }
</script>

<section class="chat-page">
  <header class="chat-page-header">
    <a class="back" href={links.repo(repo)}>← Back to {repo}</a>
    <h2>Repo chat</h2>
    <p class="muted">
      A private conversation about <code>{repo}</code>. Ask the agent
      questions about the code — it reads the repository to answer, and never
      pushes a branch, opens a PR or touches the tracker.
    </p>
  </header>

  {#if error}
    <p class="error">{error}</p>
  {/if}

  {#if chatId}
    {#if thread}
      <h3 class="thread-title">{thread.title || `Chat ${thread.chatId}`}</h3>
      {#if thread.messages.length > 0}
        <div class="scroller" bind:this={scroller}>
          {#each thread.messages as m (m.seq)}
            <div class={roleClass(m)}>
              <div class="meta">
                <strong>{m.role === "user" ? (m.author ? "@" + m.author : "you") : m.role}</strong>
                <span class="muted">· {fmtTime(m.time)}</span>
              </div>
              <div class="body">{@html renderMarkdown(m.text)}</div>
            </div>
          {/each}
        </div>
      {:else}
        <p class="muted empty">No messages yet. Say something to get started.</p>
      {/if}
      {#if awaitingReply}
        <p class="muted thinking">The agent is reading the repository…</p>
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
          <button class="primary" onclick={send} disabled={busy || !text.trim()}>
            {busy ? "Sending…" : "Send"}
          </button>
        </div>
      </div>
    {:else}
      <p class="muted">Loading…</p>
    {/if}
  {:else}
    <div class="composer new">
      <p class="muted">
        Start a chat and the agent titles it for you after its first reply.
      </p>
      <div class="actions">
        <button class="primary" onclick={startChat} disabled={busy}>
          {busy ? "Starting…" : "Start a chat"}
        </button>
      </div>
    </div>

    {#if chats.length > 0}
      <h3 class="thread-title">Recent chats</h3>
      <ul class="chat-list">
        {#each chats as c (c.chatId)}
          <li>
            <a href={links.repoChat(repo, c.chatId)}>{chatLabel(c)}</a>
            <span class="muted">
              · {c.messageCount} message{c.messageCount === 1 ? "" : "s"} · {fmtTime(c.lastActiveAt)}
            </span>
          </li>
        {/each}
      </ul>
    {/if}
  {/if}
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
  .chat-page-header p {
    margin: 0;
    font-size: 0.9rem;
  }
  .back {
    font-size: 0.9rem;
  }
  .thread-title {
    margin: 0.25rem 0 0;
    font-size: 1rem;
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
  .thinking {
    padding: 0.25rem 0.75rem;
    font-style: italic;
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
  .composer {
    display: flex;
    flex-direction: column;
    gap: 0.35rem;
    border-top: 1px solid var(--border);
    padding-top: 0.5rem;
  }
  .composer.new {
    border-top: none;
    padding-top: 0;
  }
  .composer textarea {
    width: 100%;
    box-sizing: border-box;
    resize: vertical;
    font-family: inherit;
    padding: 0.4rem 0.5rem;
  }
  .composer.new p {
    margin: 0;
    font-size: 0.9rem;
  }
  .composer .actions {
    display: flex;
    justify-content: flex-end;
  }
  .chat-list {
    list-style: none;
    padding: 0;
    margin: 0;
    display: flex;
    flex-direction: column;
    gap: 0.4rem;
  }
  .error {
    color: #b00;
    font-size: 0.9rem;
  }

  @media (max-width: 640px) {
    .chat-page {
      padding: 0.5rem;
      gap: 0.5rem;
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
