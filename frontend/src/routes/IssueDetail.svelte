<script lang="ts">
  import { onMount } from "svelte";
  import { api, ApiError, type IssueDetail, type LoopView } from "../lib/api/client";
  import { on, onSSEStatus, type FeedbackReceived, type SSEStatus } from "../lib/sse";
  import { links, navigate } from "../lib/router";
  import { forgeConnected, meState } from "../lib/state.svelte";
  import { renderMarkdown } from "../lib/markdown";
  import { extractQuestions, normaliseQuestion } from "../lib/questions";
  import QuestionsForm from "../lib/QuestionsForm.svelte";
  import TimelineStrip from "../lib/TimelineStrip.svelte";
  import Chat from "../lib/Chat.svelte";
  import Takeover from "../lib/Takeover.svelte";
  import AttachmentButton from "../lib/AttachmentButton.svelte";
  import { appendSnippet } from "../lib/attachments";

  let { loop, number }: { loop: string; number: number } = $props();

  let detail = $state<IssueDetail | null>(null);
  let prompts = $state<string[]>([]);
  let error = $state<string | null>(null);
  let busy = $state(false);
  let comment = $state("");
  let commentBox = $state<HTMLTextAreaElement | null>(null);
  // Close-with-reason modal (issue #1059): the red "Close" button opens a
  // pop-up asking for a reason, which is posted as a forge comment before the
  // issue is closed.
  let showClose = $state(false);
  let closeReason = $state("");
  let closeError = $state("");
  let toast = $state<string | null>(null);
  let toastTimer: ReturnType<typeof setTimeout> | undefined;

  // The single loop/* label drives the contextual primary actions; "Urgent"
  // toggles the queue-jump label.
  let labels = $derived(detail?.issue.labels ?? []);
  let loopLabel = $derived(labels.find((l) => l.startsWith("loop/")) ?? null);
  let isUrgent = $derived(labels.includes("Urgent"));
  let isNeedSupervisor = $derived(labels.includes("NeedSupervisor"));
  // The human-facing reason agentloop escalated to NeedSupervisor — the text
  // of the most recent escalation comment, stripped of the restart footer and
  // UI links server-side (issue #1317). Empty until the comment mirror has
  // synced it, so the banner only renders once there is something to show.
  let supervisorReason = $derived(detail?.issue.supervisorReason ?? "");
  // Whether the forge reports this issue as closed (issue #960). The loop
  // skips closed issues, so the Move-to-state / Mark urgent / Abandon
  // buttons are no-ops until it reopens — the Actions card collapses to a
  // single Reopen button, and the "Code is done" hand-off card is hidden.
  let closed = $derived(!!detail?.issue.closed);
  let canStartCoding = $derived(!closed && loopLabel === "loop/plan-done" && prompts.includes("code"));
  // Code is done and no auto-merge marker: guide the reviewer through the
  // three ways this can end (opt in to auto-merge, request changes via a
  // comment, or just open the PR to review it). The card disappears as soon
  // as the automerge label lands, mirroring the loop's own opt-in check —
  // and also once the code PR has merged, so a merged-but-still-open issue
  // (loop's issue-close hasn't run yet, or the forge did not auto-close)
  // does not read as "waiting for a human decision" (issue #934).
  let canEnableAutomerge = $derived(
    !closed &&
      loopLabel === "loop/code-done" &&
      !labels.includes("automerge") &&
      detail?.issue.codePRState !== "merged",
  );
  // Manual "Merge PR" button (issue #921): shown alongside the auto-merge
  // opt-in when the loop is parked at code-done waiting for a human. Gated
  // on waitState === "human" so the button only appears once the loop has
  // observed CI green and the PR mergeable — the same signal that toggles
  // the loop from working the issue to waiting for review.
  let canMergePR = $derived(
    canEnableAutomerge &&
      !!detail?.issue.codePRNumber &&
      detail?.issue.waitState === "human",
  );
  // The planning prompt puts open questions in a `## Questions` list at the
  // top of the body. Split them out so we can render each with its own input
  // (issue #774) and keep the raw list from appearing twice on the page.
  let extracted = $derived(extractQuestions(detail?.issue.body ?? ""));
  // The forge repo HTML root, recovered from the issue URL (built server-side
  // as <repoURL>/issues/<number>). Passed to renderMarkdown so bare `#NNN`
  // references in the body become hyperlinks to the forge (issue #986).
  let repoBase = $derived((detail?.issue.issueURL ?? "").replace(/\/issues\/\d+$/, ""));
  // Remember which individual questions the user has already answered so they
  // are not offered again on the next re-plan (issue #922). Tracked by
  // normalised question text — a re-plan that leaves an answered question in
  // the list (or drops it and adds a new one) still hides the ones the user
  // has replied to and only surfaces the fresh entries. Session-scoped so a
  // reload during the same session keeps them hidden; a new browser session
  // starts empty because the plan-side revision is authoritative.
  let answeredSetVersion = $state(0);
  let storageKey = $derived(`agentloop:answered-questions:${loop}:${number}`);
  function loadAnswered(): Set<string> {
    try {
      const raw = sessionStorage.getItem(storageKey);
      if (!raw) return new Set();
      const arr = JSON.parse(raw);
      return Array.isArray(arr) ? new Set(arr.filter((v) => typeof v === "string")) : new Set();
    } catch {
      return new Set();
    }
  }
  function saveAnswered(set: Set<string>) {
    try {
      sessionStorage.setItem(storageKey, JSON.stringify([...set]));
    } catch {
      // sessionStorage can throw (private mode, quota); the in-memory set is
      // still authoritative for the current view, so swallow the error.
    }
  }
  let visibleQuestions = $derived.by(() => {
    // Explicit reads so the derivation re-runs on relevant changes.
    void answeredSetVersion;
    void storageKey;
    const set = loadAnswered();
    return extracted.questions.filter((q) => !set.has(normaliseQuestion(q)));
  });
  // Only offer the answer form while the backend reports the questions as
  // actionable — i.e. the issue is still parked in the plan stage. Once it has
  // moved on to coding (up to and including code-done), `openQuestions` is false
  // even though the body still lists the historical questions, so a code-done
  // issue does not show a dead "Answer questions" card (issue #1001).
  let showQuestions = $derived(visibleQuestions.length > 0 && !!detail?.issue.openQuestions);
  // Prune the stored set to just the questions still present in the current
  // plan, so entries do not accumulate across unrelated re-plans.
  $effect(() => {
    void storageKey;
    if (extracted.questions.length === 0) return;
    const present = new Set(extracted.questions.map(normaliseQuestion));
    const stored = loadAnswered();
    let changed = false;
    for (const q of stored) {
      if (!present.has(q)) {
        stored.delete(q);
        changed = true;
      }
    }
    if (changed) {
      saveAnswered(stored);
      answeredSetVersion++;
    }
  });
  let commentPlaceholder = $derived(
    meState.me?.forge?.login
      ? `Comment as forge user ${meState.me.forge.login}…`
      : "Comment as forge user…",
  );

  async function load() {
    try {
      detail = await api.getIssue(loop, number);
      error = null;
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    }
  }

  async function loadPrompts() {
    try {
      const loops: LoopView[] = await api.listLoops();
      prompts = loops.find((l) => l.name === loop)?.prompts ?? [];
    } catch {
      prompts = [];
    }
  }

  $effect(() => {
    void loop;
    void number;
    load();
    loadPrompts();
  });

  onMount(() => {
    const offIssue = on("issue", () => load());
    const offFeedback = on("feedback-received", (data) => {
      const f = data as FeedbackReceived;
      if (f && f.loop === loop && f.number === number) flash("Picked up — agent is on it");
    });
    // Fallback poll (issue #907): if the SSE stream is not live for more
    // than the grace period, refetch on a 15s interval so a hostile
    // reverse proxy that buffers text/event-stream cannot leave the page
    // silently stale. The interval is torn down the moment SSE recovers.
    const FALLBACK_GRACE_MS = 10_000;
    const FALLBACK_INTERVAL_MS = 15_000;
    let pollTimer: ReturnType<typeof setInterval> | undefined;
    let graceTimer: ReturnType<typeof setTimeout> | undefined;
    const stopPolling = () => {
      if (pollTimer) {
        clearInterval(pollTimer);
        pollTimer = undefined;
      }
    };
    const offStatus = onSSEStatus((s: SSEStatus) => {
      if (graceTimer) {
        clearTimeout(graceTimer);
        graceTimer = undefined;
      }
      if (s === "live") {
        stopPolling();
        return;
      }
      graceTimer = setTimeout(() => {
        if (pollTimer) return;
        pollTimer = setInterval(() => load(), FALLBACK_INTERVAL_MS);
      }, FALLBACK_GRACE_MS);
    });
    return () => {
      offIssue();
      offFeedback();
      offStatus();
      if (graceTimer) clearTimeout(graceTimer);
      stopPolling();
    };
  });

  // A visitor landing here from the forge-side "answer them in the AgentLoop
  // UI" link (see wrapPlanQuestions in internal/loop/plan.go) arrives with
  // `#questions` in the URL, but the Answer-questions card only mounts after
  // the async issue fetch resolves — by then the browser has long since
  // stopped trying to jump to the anchor. Nudge it once the card appears so
  // the fragment actually lands on the form. Guarded so a later re-plan does
  // not re-scroll after the visitor has already moved past the card.
  let scrolledToQuestions = false;
  $effect(() => {
    if (!showQuestions || scrolledToQuestions) return;
    if (location.hash !== "#questions") return;
    scrolledToQuestions = true;
    requestAnimationFrame(() => {
      document
        .getElementById("questions")
        ?.scrollIntoView({ behavior: "smooth", block: "start" });
    });
  });

  function flash(msg: string) {
    toast = msg;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => (toast = null), 4000);
  }

  function focusComment() {
    commentBox?.focus();
    commentBox?.scrollIntoView({ behavior: "smooth", block: "center" });
  }

  // Short, human-friendly label for a run link. The run's directory name
  // (e.g. run-20260815T151330.740674732Z) is precise to the nanosecond, but
  // sub-second and even second precision is noise here — no two runs share a
  // minute. We derive the label from run.start at month/day + hour/minute
  // precision instead, intentionally dropping the year and seconds.
  function runLabel(start: string): string {
    return new Date(start).toLocaleString(undefined, {
      month: "numeric",
      day: "numeric",
      hour: "numeric",
      minute: "2-digit",
    });
  }

  // Whether a live agent currently owns this issue — actions that move the
  // issue are disabled while it does, matching the loop's own locking.
  let running = $derived(!!detail && detail.issue.hasLock && detail.issue.lockLive);
  // A developer can take the issue over once the agent's PR is open (#1516
  // B3); the server checks the rest (agent finished, PR feedback on).
  let canTakeOver = $derived(
    !closed && !!detail?.issue.codePRNumber && detail?.issue.codePRState === "open" && !isNeedSupervisor,
  );
  // Whether an agent has parked a question here waiting for a chat reply.
  // The parking flow tags the issue with a `loop/<prompt>-waiting` label
  // (see `parkForChat` in internal/loop/chat_flow.go); the Chat composer is
  // hidden unless this is true, a run is live, or the thread already carries
  // messages — matching the backend's `chat-idle` 409 guard (issue #901).
  let parked = $derived(labels.some((l) => l.startsWith("loop/") && l.endsWith("-waiting")));

  function guarded(fn: () => Promise<void>) {
    return async () => {
      if (!forgeConnected()) {
        window.dispatchEvent(new Event("open-forge-connect"));
        return;
      }
      busy = true;
      error = null;
      try {
        await fn();
      } catch (e) {
        if (e instanceof ApiError && e.code === "forge-not-connected") {
          window.dispatchEvent(new Event("open-forge-connect"));
        } else {
          error = e instanceof Error ? e.message : String(e);
        }
      } finally {
        busy = false;
      }
    };
  }

  const doTransition = (to: string) =>
    guarded(async () => {
      await api.transition(loop, number, to);
      flash(`Moved to ${to}`);
      await load();
    });

  const doUrgent = guarded(async () => {
    await api.markUrgent(loop, number);
    flash("Marked urgent");
  });
  const doClearUrgent = guarded(async () => {
    await api.clearUrgent(loop, number);
    flash("Urgent cleared");
  });
  const doClearSupervisor = guarded(async () => {
    await api.clearSupervisor(loop, number);
    flash("NeedSupervisor cleared");
    await load();
  });
  const doAbandon = guarded(async () => {
    await api.abandon(loop, number);
    flash("Loop state removed");
    await load();
  });
  // Reopen a closed issue on the forge (issue #960). The Actions card
  // collapses to this single button while `closed` is true; a successful
  // reopen reloads the issue and the card re-expands to the full set.
  const doReopen = guarded(async () => {
    await api.reopen(loop, number);
    flash("Issue reopened");
    await load();
  });
  // Close the issue and any open plan/code PR on the forge (issue #1050). The
  // backend closes the PRs best-effort and writes the closed state through to
  // the mirror, so the post-action reload swaps the Actions card for Reopen.
  // The "Close" button opens a modal that asks for a reason (issue #1059); the
  // reason is posted as a forge comment before the issue is closed, so it stays
  // attached even if the close call itself fails.
  function doClose() {
    closeReason = "";
    closeError = "";
    showClose = true;
  }
  const confirmClose = guarded(async () => {
    const reason = closeReason.trim();
    if (!reason) return;
    closeError = "";
    try {
      await api.comment(loop, number, reason);
      await api.close(loop, number);
    } catch (e) {
      closeError = e instanceof ApiError ? e.message : String(e);
      return;
    }
    showClose = false;
    flash("Issue closed");
    await load();
  });
  // Start a fresh issue for this repo (issue #1050). The green "New" button
  // opens the direct issue-creation form — not the repo chat (issue #1061).
  function doNew() {
    navigate(links.newIssue(loop));
  }
  const doEnableAutomerge = guarded(async () => {
    await api.markAutomerge(loop, number);
    flash("Auto-merge enabled — agentloop will merge when CI is green");
    await load();
  });
  // "code + automerge" (issue #931): send the plan to the coding agent and
  // opt the issue in to auto-merge in one click. Transition first so the
  // automerge label resolves against the code prompt (its owning label is
  // loop/code), which is where AutoMergeLabel is configured.
  const doCodeWithAutomerge = guarded(async () => {
    await api.transition(loop, number, "code");
    await api.markAutomerge(loop, number);
    flash("Moved to code with auto-merge enabled");
    await load();
  });
  // Manual merge (issue #921): with auto-merge off, the reviewer can press
  // Merge directly from the UI once CI has settled. The forge enforces its
  // own branch-protection and required-check rules, so a merge attempt on
  // a not-yet-green PR is rejected server-side.
  const doMergePR = guarded(async () => {
    await api.mergePR(loop, number);
    flash("Merging PR — agentloop will close the issue once it lands");
    await load();
  });
  const doComment = guarded(async () => {
    const text = comment.trim();
    if (!text) return;
    await api.comment(loop, number, text);
    comment = "";
    flash("Comment posted");
  });

  // Posts the assembled per-question answers as a single forge comment and,
  // for the "code" follow-ups, transitions the loop to the state the user
  // picked from the QuestionsForm buttons (issue #959) — one click covers both
  // "here are the answers" and "and now do X with them", saving a wait for the
  // plan agent's next tick. The "plan" (re-plan) action deliberately does NOT
  // transition: the answer comment alone drives the resumed planning session
  // via the loop's feedback poll, and relabeling to the plan input label would
  // start a fresh, comment-blind run that re-asks the same questions (issue
  // #1020). `answered` is the subset of questions the user actually filled in
  // and gets added to the persistent answered set so they stay hidden even if
  // the next plan revision still lists them (issue #922). `text` is empty when
  // the user pressed "Code" / "Code + automerge" without typing any answers —
  // the comment step is skipped in that case.
  async function doAnswers(
    text: string,
    answered: string[],
    action: "plan" | "code" | "code+automerge",
  ): Promise<void> {
    if (!forgeConnected()) {
      window.dispatchEvent(new Event("open-forge-connect"));
      throw new Error("forge not connected");
    }
    busy = true;
    error = null;
    try {
      if (text) {
        await api.comment(loop, number, text);
        const set = loadAnswered();
        for (const q of answered) set.add(normaliseQuestion(q));
        saveAnswered(set);
        answeredSetVersion++;
      }
      if (action === "plan") {
        // Do NOT relabel the issue back to the plan *input* label. The answer
        // comment we just posted is forwarded into a resumed planning session
        // by the loop's feedback poll, which scans the plan-questions /
        // plan-done labels the issue already carries. Transitioning to the
        // input label would pull the issue out of those labels and start a
        // fresh run that never sees the comment, so the agent would re-derive
        // and re-ask the same questions (issue #1020).
        flash("Answers posted — re-planning");
      } else if (action === "code") {
        await api.transition(loop, number, "code");
        flash("Moved to code");
      } else {
        // "code+automerge" — transition first so the automerge label resolves
        // against the code prompt (mirrors doCodeWithAutomerge above).
        await api.transition(loop, number, "code");
        await api.markAutomerge(loop, number);
        flash("Moved to code with auto-merge enabled");
      }
      await load();
    } catch (e) {
      if (e instanceof ApiError && e.code === "forge-not-connected") {
        window.dispatchEvent(new Event("open-forge-connect"));
      } else {
        error = e instanceof Error ? e.message : String(e);
      }
      throw e;
    } finally {
      busy = false;
    }
  }
</script>

<div class="crumbs">
  <a href={links.dashboard()}>Dashboard</a> /
  <a href={links.loop(loop)}>{loop}</a> / #{number}
</div>

{#if error}<p class="error">{error}</p>{/if}

{#if detail}
  {@const iv = detail.issue}
  <div class="row" style="justify-content:space-between;align-items:flex-start;gap:1rem">
    <h2 style="margin:0">
      #{iv.number} {iv.title || iv.prompt || "no title"}
      {#if iv.title && iv.prompt}<span class="muted" style="font-weight:normal">({iv.prompt})</span>{/if}
    </h2>
    <div class="row" style="gap:0.5rem;flex-shrink:0;align-items:center">
      {#if loopLabel}<span class="badge accent">{loopLabel}</span>{/if}
      {#if isUrgent}<span class="badge amber">Urgent</span>{/if}
      {#if isNeedSupervisor}<span class="badge red" title="Escalated to a supervisor; the loop is paused until this label is removed">NeedSupervisor</span>{/if}
      <!-- Issue #1413: the plan block stored on this issue does not validate
           (empty, or leaked raw tool-call markup). The title carries the
           detector's reason so the reader knows whether to re-run the plan
           prompt; re-running stays the existing deliberate flow, so there is
           no action button here. -->
      {#if iv.planDefect}<span class="badge amber" title={iv.planDefect}>Plan malformed</span>{/if}
      {#if running}<span class="badge accent">agent running</span>{/if}
      {#if !closed}
        <button
          class="danger"
          onclick={doClose}
          disabled={busy || running}
          title="Close this issue and any open plan/code PR on the forge"
        >
          Close
        </button>
      {/if}
      <button class="success" onclick={doNew} disabled={busy} title="Open a new issue via a direct form">
        New
      </button>
    </div>
  </div>

  <div class="row" style="gap:1rem;flex-wrap:wrap;margin:0.5rem 0 1rem;align-items:center">
    <a href={iv.issueURL} target="_blank" rel="noreferrer">Issue ↗</a>
    {#if iv.planPRURL}<a href={iv.planPRURL} target="_blank" rel="noreferrer">Plan PR #{iv.planPRNumber} ↗</a>{/if}
    {#if iv.codePRURL}
      <span class="row" style="gap:0.4rem;align-items:center">
        <a href={iv.codePRURL} target="_blank" rel="noreferrer">Code PR #{iv.codePRNumber} ↗</a>
        {#if iv.codePRCIStatus === "success"}
          <span class="badge green" title="Last CI run on the code PR passed">CI green</span>
        {:else if iv.codePRCIStatus === "failure"}
          <span class="badge red" title="Last CI run on the code PR failed">CI failed</span>
        {:else if iv.codePRCIStatus === "pending"}
          <span class="badge amber" title="CI is running on the code PR">CI running</span>
        {/if}
      </span>
    {/if}
    {#if iv.hasPlanDiff}<a href={links.planDiff(loop, number)}>Plan diff</a>{/if}
    {#if iv.codePRNumber || iv.planPRNumber}
      <a href={links.prDiff(loop, number)}>PR diff</a>
    {/if}
  </div>

  {#if isNeedSupervisor && supervisorReason}
    <!-- Why the loop paused (issue #1317): surface the escalation comment text
         prominently near the top so an operator sees the reason without
         scrolling the comment thread on the forge. -->
    <div class="card" style="margin-bottom:1rem;border-left:3px solid var(--red, #ef4444);background:rgba(239, 68, 68, 0.08)">
      <h3 style="margin-top:0">⚠️ Escalated to a supervisor</h3>
      <p class="muted" style="margin:0 0 0.6rem;color:var(--text)">
        agentloop moved this issue to <code>NeedSupervisor</code> and paused. The reason it reported:
      </p>
      <div class="md">{@html renderMarkdown(supervisorReason, repoBase)}</div>
    </div>
  {/if}

  {#if !forgeConnected()}
    <div class="card" style="margin-bottom:1rem">
      <span class="muted">Connect your forge account to act on this issue. </span>
      <button class="primary" onclick={() => window.dispatchEvent(new Event("open-forge-connect"))}>
        Connect forge
      </button>
    </div>
  {/if}

  {#if canEnableAutomerge}
    <!-- Guidance card: the code agent finished, no auto-merge marker is set,
         so this issue is parked waiting for a human decision. Nudge the
         reviewer with the three ways forward. -->
    <div class="card" style="margin-bottom:1rem">
      <h3 style="margin-top:0">Code is done — how do you want to proceed?</h3>
      <p class="muted" style="margin:0 0 0.6rem">
        The coding agent finished{iv.codePRNumber ? ` and opened PR #${iv.codePRNumber}` : ""}. Auto-merge is off, so agentloop is waiting for you.
      </p>
      <div class="actions">
        {#if canMergePR}
          <button
            class="primary"
            onclick={doMergePR}
            disabled={busy || running}
            title="Merges PR #{iv.codePRNumber} on the forge using the prompt's configured merge method."
          >
            Merge PR #{iv.codePRNumber}
          </button>
        {/if}
        <button
          class={canMergePR ? "" : "primary"}
          onclick={doEnableAutomerge}
          disabled={busy || running}
          title="Adds the `automerge` label to this issue; agentloop merges the PR as soon as CI is green and it's mergeable."
        >
          Enable auto-merge
        </button>
        {#if iv.codePRURL}
          <a href={iv.codePRURL} target="_blank" rel="noreferrer">
            Review PR #{iv.codePRNumber} ↗
          </a>
        {/if}
        <button
          onclick={focusComment}
          disabled={busy}
          title="Post a comment describing what to change; the coding agent will resume."
        >
          Request changes
        </button>
      </div>
    </div>
  {/if}

  <div class="card">
    <h3>Actions</h3>
    {#if closed}
      <!-- Closed on the forge (issue #960): the loop skips closed issues, so
           Move-to-state / Mark urgent / Abandon are no-ops. The only
           meaningful action is Reopen. -->
      <p class="muted" style="margin:0 0 0.6rem">
        This issue is closed on the forge. Reopen it to let the loop act on it again.
      </p>
      <div class="actions">
        <button class="primary" onclick={doReopen} disabled={busy}>
          Reopen issue
        </button>
      </div>
    {:else}
      {#if isNeedSupervisor}
        <div class="card" style="border-left:3px solid var(--red, #ef4444); background:rgba(239, 68, 68, 0.08); margin-bottom:0.8rem; padding:0.6rem 0.8rem">
          <p class="muted" style="margin:0 0 0.4rem; color:var(--text)">
            ⚠️ This issue is escalated (<code>NeedSupervisor</code>). The loop is paused until this label is removed.
          </p>
          <button class="danger" onclick={doClearSupervisor} disabled={busy}>
            Remove NeedSupervisor
          </button>
        </div>
      {/if}
      {#if canStartCoding}
        <!-- Contextual primary actions when the plan is done: pick between
             starting the coding agent, or starting it with auto-merge already
             opted in so agentloop merges the PR once CI is green (issue #931). -->
        <div class="actions">
          <button class="primary" onclick={doTransition("code")} disabled={busy || running}>
            code
          </button>
          <button class="primary" onclick={doCodeWithAutomerge} disabled={busy || running}>
            code + automerge
          </button>
          <button onclick={focusComment} disabled={busy}>Request changes</button>
        </div>
      {/if}
      <div class="muted" style="margin:0.4rem 0">Move to state:</div>
      <div class="actions">
        {#each prompts as p (p)}
          {@const active = loopLabel === `loop/${p}`}
          <button onclick={doTransition(p)} disabled={busy || running || active} title={active ? "current state" : ""}>
            {p}{active ? " ✓" : ""}
          </button>
        {/each}
        {#if prompts.length === 0}<span class="muted">no prompts configured</span>{/if}
      </div>
      <div class="actions">
        {#if isUrgent}
          <button onclick={doClearUrgent} disabled={busy}>Clear urgent</button>
        {:else}
          <button onclick={doUrgent} disabled={busy}>Mark urgent</button>
        {/if}
        <button onclick={doAbandon} disabled={busy || running || !loopLabel} title={loopLabel ? "" : "no loop state to strip"}>
          Abandon (strip loop state)
        </button>
      </div>
    {/if}
  </div>

  <Takeover {loop} {number} {running} {canTakeOver} />

  {#if showQuestions}
    <div id="questions" class="card" style="margin-top:1rem">
      <h3>Answer questions</h3>
      <QuestionsForm questions={visibleQuestions} disabled={busy} onSubmit={doAnswers} />
    </div>
  {/if}

  {#if extracted.bodyWithoutQuestions}
    <div class="card" style="margin-top:1rem">
      <details open class="collapsible-card">
        <summary>Issue body</summary>
        <div class="md" style="margin-top:0.6rem">{@html renderMarkdown(extracted.bodyWithoutQuestions, repoBase)}</div>
      </details>
    </div>
  {/if}

  <div class="card" style="margin-top:1rem">
    <h3>
      Chat
      <a href={links.issueChat(loop, number)} title="Open in a phone-friendly full-screen view" style="font-size:0.85rem;font-weight:normal;margin-left:0.5rem">↗ open full screen</a>
    </h3>
    <p class="muted" style="margin:0 0 0.5rem;font-size:0.9rem">Private thread — used to answer questions the agent parks on this issue.</p>
    <Chat {loop} {number} {running} {parked} />
  </div>

  <div class="card" style="margin-top:1rem">
    <h3>Feedback</h3>
    <p class="muted" style="margin:0 0 0.5rem;font-size:0.9rem">Public comment posted on the forge issue.</p>
    <textarea aria-label="Forge comment" bind:this={commentBox} bind:value={comment} placeholder={commentPlaceholder} disabled={busy}></textarea>
    <div class="actions">
      <AttachmentButton {loop} disabled={busy} onInsert={(s) => (comment = appendSnippet(comment, s))} />
      <button class="primary" onclick={doComment} disabled={busy || !comment.trim()}>
        Post comment
      </button>
    </div>
  </div>

  <div class="card" style="margin-top:1rem">
    <h3>Timeline</h3>
    <TimelineStrip segments={detail.timeline ?? []} />
  </div>

  <div class="card" style="margin-top:1rem">
    <h3>Latest runs</h3>
    {#if detail.runs.length === 0}
      <p class="muted">No runs yet.</p>
    {:else}
      {@const showAccount = detail.runs.some((r) => !!r.account)}
      <table>
        <thead>
          <tr>
            <th>Run</th>
            <th>Result</th>
            {#if showAccount}<th>Account</th>{/if}
          </tr>
        </thead>
        <tbody>
          {#each detail.runs as run (run.id)}
            <tr>
              <td>
                <a href={links.run(loop, number, run.name)} title={run.name}>{runLabel(run.start)}</a>
              </td>
              <td>
                {#if run.result?.success}
                  <span class="badge green">success</span>
                {:else if run.result}
                  <span class="badge red">{run.result.errorKind || "failed"}</span>
                {:else}
                  <span class="muted">—</span>
                {/if}
              </td>
              {#if showAccount}
                <td class="muted" title="Operator-supplied account label from the repo's acpx-config">
                  {run.account || "—"}
                </td>
              {/if}
            </tr>
          {/each}
        </tbody>
      </table>
      {#if detail.totalRuns > detail.runs.length}
        <p class="muted">Showing {detail.runs.length} of {detail.totalRuns} runs.</p>
      {/if}
    {/if}
  </div>
{/if}

{#if showClose}
  <div class="modal-backdrop" role="dialog" aria-modal="true" aria-label="Close issue">
    <div class="modal">
      <h3 style="margin-top:0">Close issue #{number}?</h3>
      <p class="muted">
        This closes the issue and any open plan/code PR on the forge without
        merging. Your reason is posted as a public comment on the issue.
      </p>
      <textarea
        aria-label="Close reason"
        bind:value={closeReason}
        placeholder="Why are you closing this issue?"
        disabled={busy}
      ></textarea>
      {#if closeError}<p class="error">{closeError}</p>{/if}
      <div class="actions">
        <button type="button" onclick={() => (showClose = false)} disabled={busy}>Cancel</button>
        <button
          type="button"
          class="danger"
          onclick={confirmClose}
          disabled={busy || !closeReason.trim()}
        >
          Close issue
        </button>
      </div>
    </div>
  </div>
{/if}

{#if toast}
  <div class="toast">{toast}</div>
{/if}

<style>
  .collapsible-card > summary {
    cursor: pointer;
    font-weight: 600;
    font-size: 1.17em;
  }
</style>
