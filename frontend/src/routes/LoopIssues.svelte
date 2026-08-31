<script lang="ts">
  import { onMount } from "svelte";
  import { api, type IssueView, type LoopView } from "../lib/api/client";
  import { on, onSSEStatus, type SSEStatus } from "../lib/sse";
  import { links, navigate } from "../lib/router";
  import {
    rateLimitState,
    formatCountdown,
    forgeLabelFromRepo,
  } from "../lib/rateLimits.svelte";
  import { statusOf } from "../lib/issueStatus";
  import { dashboardState, initDashboardStream } from "../lib/state.svelte";
  import WaitingForYou from "../lib/WaitingForYou.svelte";
  import WaitBadge from "../lib/WaitBadge.svelte";

  let { loop }: { loop: string } = $props();

  // Live "Waiting for you" counts for the breadcrumb badges and the repo-scoped
  // view at the top of the page. Sourced from the shared dashboard store so the
  // numbers stay in lockstep with the dashboard without a second fetch (issue
  // #1037).
  const waitingForYou = $derived(dashboardState.view?.waitingForYou ?? null);
  const waitingTotal = $derived(waitingForYou?.total ?? 0);
  const repoWaiting = $derived(waitingForYou?.counts?.[loop] ?? 0);

  // Webhook-wired status drives the "no webhook wired" warning banner.
  // Sourced from listLoops rather than a per-loop endpoint so we do not add
  // a new API route just for these two fields. The daemon backs the flag
  // with mirrorRegistry.webhookStatusFor; a serve-mode server without a
  // live mirror reports webhookConfigured=true so we stay silent then. See
  // issue #713.
  let webhookConfigured = $state<boolean | null>(null);
  let webhookReason = $state<string>("");

  // Page size matches DefaultIssuePageSize on the server; first paint stays
  // light even on loops with hundreds of issues. Older issues come in via
  // "Load more" so the user is never blocked on a long list they don't care
  // about.
  const PAGE_SIZE = 50;

  let issues = $state<IssueView[]>([]);
  let total = $state(0);
  let error = $state<string | null>(null);
  let loading = $state(true);
  let appending = $state(false);

  // Filter state — sourced from the URL on first paint so a deep link or
  // refresh restores the same view. Mutations are pushed back into the URL via
  // `history.replaceState` so the back button does not get spammed with one
  // entry per keystroke. See issue #541.
  type WaitState =
    | "running"
    | "stale"
    | "ci"
    | "human"
    | "supervisor"
    | "agent"
    | "failed"
    | "closed"
    | "nolabel";
  // Closed issues are hidden by default (issue #895); toggling the "closed"
  // chip opts them back into the list. "nolabel" issues are open but carry
  // no loop/* label, so agentloop will not process them until a human
  // classifies them (issue #949).
  const WAIT_STATES: { value: WaitState; label: string }[] = [
    { value: "running", label: "running" },
    { value: "ci", label: "waiting for CI" },
    { value: "supervisor", label: "needs supervisor" },
    { value: "human", label: "waiting for human" },
    { value: "agent", label: "waiting for agent" },
    { value: "failed", label: "failed" },
    { value: "stale", label: "stale lock" },
    { value: "nolabel", label: "no loop/* label" },
    { value: "closed", label: "closed" },
  ];
  const AGE_OPTIONS = [
    { value: "", label: "any age" },
    { value: "3600", label: "last hour" },
    { value: "86400", label: "last 24h" },
    { value: "604800", label: "last 7 days" },
    { value: "2592000", label: "last 30 days" },
  ];

  function readQuery(): URLSearchParams {
    return new URLSearchParams(location.search);
  }
  const initial = readQuery();
  let q = $state(initial.get("q") ?? "");
  let waits = $state<WaitState[]>(parseWaits(initial.getAll("wait")));
  let hasPR = $state<"" | "true" | "false">(parseHasPR(initial.get("hasPR")));
  let ageMaxSeconds = $state(initial.get("ageMaxSeconds") ?? "");
  let labelInput = $state("");
  let activeLabels = $state<string[]>(initial.getAll("label"));

  function parseWaits(values: string[]): WaitState[] {
    const allowed = new Set(WAIT_STATES.map((s) => s.value));
    return values.filter((v): v is WaitState => allowed.has(v as WaitState));
  }
  function parseHasPR(v: string | null): "" | "true" | "false" {
    return v === "true" || v === "false" ? v : "";
  }

  // Build the URL query string the request and the address bar share. Kept in
  // one helper so the two stay in lockstep (a divergence would surface as the
  // URL not matching the actual filter applied).
  function currentParams(): URLSearchParams {
    const p = new URLSearchParams();
    const trimmed = q.trim();
    if (trimmed) p.set("q", trimmed);
    for (const w of waits) p.append("wait", w);
    for (const l of activeLabels) p.append("label", l);
    if (hasPR) p.set("hasPR", hasPR);
    if (ageMaxSeconds) p.set("ageMaxSeconds", ageMaxSeconds);
    return p;
  }
  function syncURL() {
    const qs = currentParams().toString();
    const next = location.pathname + (qs ? `?${qs}` : "");
    history.replaceState({}, "", next);
  }

  async function loadFirstPage() {
    loading = true;
    // Client-side half of the loop-page latency measurement (issue #967). The
    // server's per-phase breakdown rides in the response's Server-Timing header
    // (visible in DevTools → Network); this logs the round-trip the user
    // actually waits on so a slow network is not mistaken for a slow handler.
    const t0 = performance.now();
    try {
      const page = await api.listIssues(loop, {
        offset: 0,
        limit: PAGE_SIZE,
        ...filterOpts(),
      });
      issues = page.issues;
      total = page.totalIssues;
      error = null;
      console.debug("LoopIssues: initial fetch", {
        loop,
        ms: Math.round(performance.now() - t0),
        returned: page.issues.length,
        total: page.totalIssues,
      });
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    } finally {
      loading = false;
    }
  }

  async function loadMore() {
    if (appending) return;
    appending = true;
    try {
      const page = await api.listIssues(loop, {
        offset: issues.length,
        limit: PAGE_SIZE,
        ...filterOpts(),
      });
      // Deduplicate against the head we already hold — an SSE refresh might
      // have shifted things while the user clicked.
      const seen = new Set(issues.map((iv) => iv.number));
      const append = page.issues.filter((iv) => !seen.has(iv.number));
      issues = issues.concat(append);
      total = page.totalIssues;
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    } finally {
      appending = false;
    }
  }

  function filterOpts() {
    return {
      q: q.trim() || undefined,
      wait: waits.length ? waits : undefined,
      label: activeLabels.length ? activeLabels : undefined,
      hasPR: hasPR === "" ? undefined : hasPR === "true",
      ageMaxSeconds: ageMaxSeconds ? Number(ageMaxSeconds) : undefined,
    };
  }

  async function loadLoopMeta() {
    try {
      const loops: LoopView[] = await api.listLoops();
      const lv = loops.find((l) => l.name === loop);
      webhookConfigured = lv ? lv.webhookConfigured : null;
      webhookReason = lv ? lv.webhookReason : "";
    } catch {
      // Best-effort — a listLoops failure just hides the banner rather than
      // colouring the whole page with an unrelated error.
      webhookConfigured = null;
      webhookReason = "";
    }
  }

  // Reload whenever the route's loop changes.
  $effect(() => {
    void loop;
    loadFirstPage();
    loadLoopMeta();
  });

  // Debounced reload when any filter changes — the URL is updated on every
  // tick so the back-button history stays clean, but the network request only
  // fires once the user pauses typing. The dependency on every filter input is
  // explicit so Svelte's reactivity tracks them all.
  let reloadTimer: number | undefined;
  $effect(() => {
    void q;
    void waits;
    void activeLabels;
    void hasPR;
    void ageMaxSeconds;
    syncURL();
    if (reloadTimer) window.clearTimeout(reloadTimer);
    reloadTimer = window.setTimeout(() => {
      reloadTimer = undefined;
      loadFirstPage();
    }, 250);
  });

  onMount(() => {
    // Populate + keep the shared dashboard store fresh so the breadcrumb
    // badges and the repo-scoped "Waiting for you" view have live counts.
    initDashboardStream();
    const off = on("issue", () => refreshHead());
    // Fallback poll (issue #907): if the SSE stream drops out (e.g. a
    // reverse proxy buffering text/event-stream), refresh the list on a
    // 15s interval so the page never sits stale. The interval is torn
    // down the moment SSE recovers.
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
        pollTimer = setInterval(() => refreshHead(), FALLBACK_INTERVAL_MS);
      }, FALLBACK_GRACE_MS);
    });
    return () => {
      off();
      offStatus();
      if (graceTimer) clearTimeout(graceTimer);
      stopPolling();
      if (reloadTimer) window.clearTimeout(reloadTimer);
    };
  });

  async function refreshHead() {
    // Match what is already loaded so an issue moving up doesn't strand the
    // user mid-scroll. If the user hasn't paged at all we just reload the
    // first page.
    const limit = Math.max(issues.length, PAGE_SIZE);
    try {
      const page = await api.listIssues(loop, {
        offset: 0,
        limit,
        ...filterOpts(),
      });
      issues = page.issues;
      total = page.totalIssues;
      error = null;
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    }
  }

  function toggleWait(w: WaitState) {
    waits = waits.includes(w) ? waits.filter((x) => x !== w) : [...waits, w];
  }
  function addLabel() {
    const v = labelInput.trim();
    if (!v) return;
    if (!activeLabels.includes(v)) activeLabels = [...activeLabels, v];
    labelInput = "";
  }
  function removeLabel(l: string) {
    activeLabels = activeLabels.filter((x) => x !== l);
  }
  function clearFilters() {
    q = "";
    waits = [];
    activeLabels = [];
    hasPR = "";
    ageMaxSeconds = "";
    labelInput = "";
  }
  const filtersActive = $derived(
    !!q ||
      waits.length > 0 ||
      activeLabels.length > 0 ||
      hasPR !== "" ||
      ageMaxSeconds !== "",
  );

  // Label suggestions come from the labels we already see on the loaded page —
  // good enough for v1 without a dedicated endpoint. A loop with hundreds of
  // distinct labels would want a server-side index; flagged in the PR as a
  // follow-up.
  const labelSuggestions = $derived.by(() => {
    const seen = new Set<string>();
    for (const iv of issues) for (const l of iv.labels) seen.add(l);
    for (const l of activeLabels) seen.delete(l);
    return Array.from(seen).sort();
  });

  // Per-loop forge rate-limit detail (issue #511). When this loop's repo is
  // currently throttled the view shows the kind (primary/secondary) and a
  // live countdown so the operator can tell the loop apart from "stuck".
  const loopRateLimits = $derived(
    rateLimitState.view.active.filter((e) => e.loop === loop),
  );
  // Name the concrete forge (issue #611). All entries in loopRateLimits
  // share this loop's repo, so the first entry's URL is representative.
  const loopForgeLabel = $derived(
    loopRateLimits.length > 0 ? forgeLabelFromRepo(loopRateLimits[0].repo) : "Forge",
  );
  let now = $state(new Date());
  onMount(() => {
    const id = window.setInterval(() => (now = new Date()), 1000);
    return () => window.clearInterval(id);
  });

  // bodyPreview returns a single-line snippet of the issue body so each row
  // has some prose context beyond labels/prompt. Leading markdown decoration
  // is stripped; the result is truncated so a long opening paragraph does not
  // dominate the row.
  function bodyPreview(body: string): string {
    if (!body) return "";
    const line = body
      .split("\n")
      .map((l) => l.trim())
      .find((l) => l.length > 0 && !l.startsWith("<!--"));
    if (!line) return "";
    const stripped = line.replace(/^[#>\-*]+\s*/, "");
    return stripped.length > 140 ? stripped.slice(0, 137) + "…" : stripped;
  }

  // prBadgeClass maps a PR's lifecycle state to a shared .badge.<colour>
  // class so open/merged/closed PRs are visually distinct at a glance.
  // Empty (mirror has not synced the PR yet) falls back to the grey used
  // elsewhere for "unknown"-style badges. See issue #926.
  function prBadgeClass(state: string): string {
    switch (state) {
      case "open":
        return "green";
      case "merged":
        return "purple";
      case "closed":
        return "red";
      default:
        return "grey";
    }
  }
</script>

<div class="crumbs">
  <a href={links.dashboard()}
    >Dashboard<WaitBadge count={waitingTotal} title={`${waitingTotal} waiting for you across all repos`} /></a
  >
  / {loop}<WaitBadge count={repoWaiting} title={`${repoWaiting} waiting for you in ${loop}`} />
</div>
<div class="row" style="align-items:baseline;gap:1rem">
  <h2 style="margin-right:auto">{loop}</h2>
  <a href={links.repo(loop)}>Repo config →</a>
  <a href={links.loopTokens(loop)}>Token spend overview →</a>
  <button class="success" onclick={() => navigate(links.newIssue(loop))}>New issue</button>
</div>

<WaitingForYou view={waitingForYou} repo={loop} />

{#if webhookConfigured === false}
  <div class="no-webhook-banner" role="status" aria-live="polite">
    <strong>No webhook wired</strong>
    <span>
      This loop only reacts on the <code>--interval</code> safety-net tick, so
      issue pickup, CI-gate resume and dependency unblocking wait up to that
      interval.
      {#if webhookReason}
        Reason: <code>{webhookReason}</code>.
      {/if}
      See the
      <a href="/docs/running#webhooks" target="_blank" rel="noopener">webhook guide</a>
      to wire delivery.
    </span>
  </div>
{/if}

{#if loopRateLimits.length > 0}
  <div class="loop-rate-limit" role="status" aria-live="polite">
    <strong>{loopForgeLabel} rate-limited</strong>
    {#each loopRateLimits as e (e.kind + e.repo)}
      <span class="entry">
        kind: <b>{e.kind}</b> &middot; reset in
        <span class="countdown">{formatCountdown(e.limitedUntil, now)}</span>
        <span class="muted">({e.repo})</span>
      </span>
    {/each}
  </div>
{/if}

<div class="filter-bar" role="search" aria-label="Filter issues">
  <input
    type="search"
    placeholder="Search title, prompt or #number…"
    bind:value={q}
    aria-label="Search issues"
  />
  <div class="chips">
    {#each WAIT_STATES as ws (ws.value)}
      <button
        type="button"
        class="chip"
        class:active={waits.includes(ws.value)}
        onclick={() => toggleWait(ws.value)}
      >
        {ws.label}
      </button>
    {/each}
  </div>
  <label class="inline">
    PR:
    <select bind:value={hasPR} aria-label="Has PR">
      <option value="">any</option>
      <option value="true">has PR</option>
      <option value="false">no PR</option>
    </select>
  </label>
  <label class="inline">
    Age:
    <select bind:value={ageMaxSeconds} aria-label="Latest run age">
      {#each AGE_OPTIONS as opt (opt.value)}
        <option value={opt.value}>{opt.label}</option>
      {/each}
    </select>
  </label>
  <div class="labels-input">
    <input
      type="text"
      list="label-suggestions"
      placeholder="Filter by label…"
      bind:value={labelInput}
      onkeydown={(e) => {
        if (e.key === "Enter") {
          e.preventDefault();
          addLabel();
        }
      }}
      aria-label="Add label filter"
    />
    <datalist id="label-suggestions">
      {#each labelSuggestions as l (l)}
        <option value={l}></option>
      {/each}
    </datalist>
    <button type="button" onclick={addLabel} disabled={!labelInput.trim()}>
      Add
    </button>
  </div>
  {#if activeLabels.length > 0}
    <div class="active-labels">
      {#each activeLabels as l (l)}
        <span class="active-label">
          {l}
          <button
            type="button"
            class="remove"
            onclick={() => removeLabel(l)}
            aria-label={`Remove ${l}`}>×</button
          >
        </span>
      {/each}
    </div>
  {/if}
  {#if filtersActive}
    <button type="button" class="clear" onclick={clearFilters}>
      Clear filters
    </button>
  {/if}
</div>

{#if error}<p class="error">{error}</p>{/if}
{#if loading && issues.length === 0}
  <p class="muted">Loading…</p>
{/if}

{#if issues.length > 0}
  <table>
    <thead>
      <tr><th>#</th><th>Issue</th><th>PR</th><th>Status</th><th>Latest run</th></tr>
    </thead>
    <tbody>
      {#each issues as iv (iv.number)}
        {@const st = statusOf(iv)}
        {@const loopLabel = iv.labels.find((l) => l.startsWith("loop/"))}
        {@const preview = bodyPreview(iv.body)}
        <tr class="clickable" onclick={() => navigate(links.issue(loop, iv.number))}>
          <td>{iv.number}</td>
          <td>
            <div class="title">{iv.title || iv.prompt || `Issue #${iv.number}`}</div>
            <div class="row meta">
              {#if loopLabel}<span class="badge accent">{loopLabel}</span>{/if}
              {#if iv.labels.includes("Urgent")}<span class="badge amber">Urgent</span>{/if}
              {#if iv.prompt && iv.title}<span class="muted">{iv.prompt}</span>{/if}
            </div>
            {#if preview}<div class="preview muted">{preview}</div>{/if}
          </td>
          <td class="pr-cell">
            {#if iv.planPRNumber}
              <a
                href={iv.planPRURL}
                class="badge {prBadgeClass(iv.planPRState)} pr-badge"
                target="_blank"
                rel="noopener"
                onclick={(e) => e.stopPropagation()}
                title={iv.planPRState ? `plan PR #${iv.planPRNumber} — ${iv.planPRState}` : `plan PR #${iv.planPRNumber} — state not yet mirrored`}
              >plan #{iv.planPRNumber}{#if iv.planPRState} · {iv.planPRState}{/if}</a>
            {/if}
            {#if iv.codePRNumber}
              <a
                href={iv.codePRURL}
                class="badge {prBadgeClass(iv.codePRState)} pr-badge"
                target="_blank"
                rel="noopener"
                onclick={(e) => e.stopPropagation()}
                title={iv.codePRState ? `code PR #${iv.codePRNumber} — ${iv.codePRState}` : `code PR #${iv.codePRNumber} — state not yet mirrored`}
              >code #{iv.codePRNumber}{#if iv.codePRState} · {iv.codePRState}{/if}</a>
            {/if}
            {#if !iv.planPRNumber && !iv.codePRNumber}<span class="muted">—</span>{/if}
          </td>
          <td>
            <span class="badge {st.cls}" title={st.detail || ""}>{st.label}</span>
            {#if iv.blockedUntil}
              <span class="muted countdown" title="Block expected to lift at {new Date(iv.blockedUntil).toLocaleString()}">
                {formatCountdown(iv.blockedUntil, now)}
              </span>
            {/if}
          </td>
          <td class="muted">
            {iv.hasLatestRun ? new Date(iv.latestRunStart).toLocaleString() : "—"}
          </td>
        </tr>
      {/each}
    </tbody>
  </table>
  {#if issues.length < total}
    <div class="row" style="justify-content:center;margin-top:0.75rem">
      <button onclick={loadMore} disabled={appending}>
        {appending ? "Loading…" : `Load more (${total - issues.length} older)`}
      </button>
    </div>
  {/if}
{:else if !loading}
  {#if filtersActive}
    <p class="muted">
      No issues match these filters.
      <button type="button" class="link" onclick={clearFilters}>Clear filters</button>
    </p>
  {:else}
    <p class="muted">No issues tracked in this repo yet.</p>
  {/if}
{/if}

<style>
  .title {
    font-weight: 600;
  }
  .meta {
    margin-top: 0.25rem;
    gap: 0.4rem;
    flex-wrap: wrap;
  }
  .preview {
    margin-top: 0.25rem;
    font-size: 0.9em;
  }
  .countdown {
    font-variant-numeric: tabular-nums;
    margin-left: 0.4rem;
    font-size: 0.85em;
  }
  .loop-rate-limit {
    background: #fff7e0;
    color: #5a3d00;
    border: 1px solid #e3c870;
    border-radius: 4px;
    padding: 0.5rem 0.75rem;
    margin-bottom: 0.75rem;
    font-size: 0.9rem;
    display: flex;
    flex-wrap: wrap;
    gap: 0.75rem;
    align-items: center;
  }
  .no-webhook-banner {
    background: #fff7e0;
    color: #5a3d00;
    border: 1px solid #e3c870;
    border-radius: 4px;
    padding: 0.5rem 0.75rem;
    margin-bottom: 0.75rem;
    font-size: 0.9rem;
    display: flex;
    flex-wrap: wrap;
    gap: 0.5rem;
    align-items: baseline;
  }
  .no-webhook-banner a {
    color: inherit;
    text-decoration: underline;
  }
  .loop-rate-limit .entry {
    display: inline-flex;
    gap: 0.4rem;
    align-items: baseline;
  }
  .loop-rate-limit .countdown {
    font-variant-numeric: tabular-nums;
    font-weight: 600;
  }
  .loop-rate-limit .muted {
    opacity: 0.75;
  }
  .filter-bar {
    display: flex;
    flex-wrap: wrap;
    gap: 0.5rem 0.75rem;
    align-items: center;
    margin-bottom: 0.75rem;
    padding: 0.5rem 0.75rem;
    background: var(--panel, #f6f6f7);
    border: 1px solid var(--border, #e1e1e3);
    border-radius: 4px;
  }
  .filter-bar input[type="search"],
  .filter-bar input[type="text"] {
    padding: 0.25rem 0.5rem;
    min-width: 14rem;
  }
  .filter-bar .inline {
    display: inline-flex;
    align-items: center;
    gap: 0.3rem;
    font-size: 0.9rem;
  }
  .chips {
    display: flex;
    flex-wrap: wrap;
    gap: 0.3rem;
  }
  .chip {
    font-size: 0.8rem;
    padding: 0.2rem 0.55rem;
    border-radius: 999px;
    border: 1px solid var(--border, #cccccf);
    background: transparent;
    cursor: pointer;
  }
  .chip.active {
    background: #1f6feb;
    color: white;
    border-color: #1f6feb;
  }
  .labels-input {
    display: inline-flex;
    gap: 0.25rem;
    align-items: center;
  }
  .active-labels {
    display: inline-flex;
    flex-wrap: wrap;
    gap: 0.3rem;
  }
  .active-label {
    display: inline-flex;
    align-items: center;
    gap: 0.25rem;
    padding: 0.15rem 0.45rem;
    font-size: 0.8rem;
    background: #e7eefe;
    color: #1f3a93;
    border-radius: 4px;
  }
  .active-label .remove {
    background: none;
    border: none;
    color: inherit;
    cursor: pointer;
    font-size: 1rem;
    line-height: 1;
    padding: 0 0.1rem;
  }
  .clear {
    margin-left: auto;
    font-size: 0.85rem;
  }
  .link {
    background: none;
    border: none;
    color: #1f6feb;
    cursor: pointer;
    padding: 0;
    text-decoration: underline;
    font: inherit;
  }
  .pr-cell {
    display: flex;
    flex-wrap: wrap;
    gap: 0.3rem;
    align-items: center;
    white-space: nowrap;
  }
  .pr-badge {
    text-decoration: none;
  }
  .pr-badge:hover {
    text-decoration: underline;
  }
</style>
