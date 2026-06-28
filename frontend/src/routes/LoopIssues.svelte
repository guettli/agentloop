<script lang="ts">
  import { onMount } from "svelte";
  import { api, type IssueView } from "../lib/api/client";
  import { on } from "../lib/sse";
  import { links, navigate } from "../lib/router";
  import { rateLimitState, formatCountdown } from "../lib/rateLimits.svelte";

  let { loop }: { loop: string } = $props();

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

  async function loadFirstPage() {
    loading = true;
    try {
      const page = await api.listIssues(loop, { offset: 0, limit: PAGE_SIZE });
      issues = page.issues;
      total = page.totalIssues;
      error = null;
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

  // Reload whenever the route's loop changes.
  $effect(() => {
    void loop;
    loadFirstPage();
  });

  onMount(() =>
    // Issue changes refresh the first page in place. We do not re-fetch the
    // tail — the user explicitly asked for older issues via "Load more", so
    // a running issue floats to the top without forcing a full reload.
    on("issue", () => refreshHead()),
  );

  async function refreshHead() {
    // Match what is already loaded so an issue moving up doesn't strand the
    // user mid-scroll. If the user hasn't paged at all we just reload the
    // first page.
    const limit = Math.max(issues.length, PAGE_SIZE);
    try {
      const page = await api.listIssues(loop, { offset: 0, limit });
      issues = page.issues;
      total = page.totalIssues;
      error = null;
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    }
  }

  function statusOf(iv: IssueView): { label: string; cls: string; detail?: string } {
    if (iv.hasLock && iv.lockLive) return { label: "running", cls: "accent" };
    if (iv.hasLock && !iv.lockLive) return { label: "stale lock", cls: "red" };
    if (iv.result && !iv.result.success) return { label: "failed", cls: "red" };
    if (iv.result && iv.result.success) return { label: "done", cls: "green" };
    // A loop-reported block (rate-limited, forge-error, ...) on an otherwise
    // idle issue replaces the generic "idle" badge so the operator can tell
    // why nothing is happening on this row (#552).
    if (iv.blockedReason) {
      return { label: iv.blockedReason, cls: "amber", detail: iv.blockedDetail };
    }
    // Stub-only rows are issues the webhook saw but the tick has not yet
    // adopted (#552). Surface them as "pending" rather than "idle" so a
    // freshly-opened ticket is visibly new while the loop is rate-limited.
    if (iv.stub) return { label: "pending", cls: "amber" };
    return { label: "idle", cls: "grey" };
  }

  // Per-loop forge rate-limit detail (issue #511). When this loop's repo is
  // currently throttled the view shows the kind (primary/secondary) and a
  // live countdown so the operator can tell the loop apart from "stuck".
  const loopRateLimits = $derived(
    rateLimitState.view.active.filter((e) => e.loop === loop),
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
</script>

<div class="crumbs"><a href={links.dashboard()}>Dashboard</a> / {loop}</div>
<div class="row" style="align-items:baseline;gap:1rem">
  <h2 style="margin-right:auto">{loop}</h2>
  <a href={links.loopTokens(loop)}>Token spend overview →</a>
</div>

{#if loopRateLimits.length > 0}
  <div class="loop-rate-limit" role="status" aria-live="polite">
    <strong>Forge rate-limited</strong>
    {#each loopRateLimits as e (e.kind + e.repo)}
      <span class="entry">
        kind: <b>{e.kind}</b> &middot; reset in
        <span class="countdown">{formatCountdown(e.limitedUntil, now)}</span>
        <span class="muted">({e.repo})</span>
      </span>
    {/each}
  </div>
{/if}

{#if error}<p class="error">{error}</p>{/if}
{#if loading && issues.length === 0}
  <p class="muted">Loading…</p>
{/if}

{#if issues.length > 0}
  <table>
    <thead>
      <tr><th>#</th><th>Issue</th><th>Status</th><th>Latest run</th></tr>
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
              {#if iv.planPRNumber}<span class="badge grey">plan PR #{iv.planPRNumber}</span>{/if}
              {#if iv.codePRNumber}<span class="badge grey">code PR #{iv.codePRNumber}</span>{/if}
            </div>
            {#if preview}<div class="preview muted">{preview}</div>{/if}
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
  <p class="muted">No issues tracked in this loop yet.</p>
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
</style>
