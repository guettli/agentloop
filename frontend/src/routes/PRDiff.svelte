<script lang="ts">
  import { onMount } from "svelte";
  import { api, ApiError, type PRDiff as PRDiffPayload, type PRDiffFile } from "../lib/api/client";
  import { links } from "../lib/router";
  import { diffLines, type DiffLine } from "../lib/diff";

  let { loop, number }: { loop: string; number: number } = $props();

  let payload = $state<PRDiffPayload | null>(null);
  let error = $state<string | null>(null);
  // branchGone is set for the 410 case (PR head branch deleted on the forge,
  // no local SHA still resolvable — issue #876). Renders a friendly empty
  // state with an "Open PR" link instead of a raw git error.
  let branchGone = $state(false);
  let loading = $state(true);

  // Files whose diff would be more than this many lines are collapsed by
  // default so the initial paint stays responsive on mobile. The operator
  // taps the file header to expand.
  const AUTO_COLLAPSE_LINES = 300;

  // Track per-file expansion in a plain object keyed by path so the SPA does
  // not repaint the whole page when the operator collapses one entry.
  let expanded = $state<Record<string, boolean>>({});

  async function load() {
    loading = true;
    try {
      payload = await api.getPRDiff(loop, number);
      error = null;
      branchGone = false;
    } catch (e) {
      if (e instanceof ApiError && e.status === 410) {
        branchGone = true;
        error = null;
      } else {
        branchGone = false;
        error = e instanceof Error ? e.message : String(e);
      }
      payload = null;
    } finally {
      loading = false;
    }
  }

  $effect(() => {
    void loop;
    void number;
    load();
  });

  onMount(load);

  // Computed unified diff per file. Empty for binary / truncated / unchanged.
  function diffFor(f: PRDiffFile): DiffLine[] {
    if (f.binary || f.truncated) return [];
    return diffLines(f.oldText || "", f.newText || "");
  }

  function isExpanded(f: PRDiffFile, d: DiffLine[]): boolean {
    if (expanded[f.path] !== undefined) return expanded[f.path];
    return d.length <= AUTO_COLLAPSE_LINES;
  }

  function toggle(path: string) {
    expanded[path] = !(expanded[path] ?? false);
  }

  // Header stats — total +/- across the PR.
  let stats = $derived.by(() => {
    let added = 0;
    let removed = 0;
    let files = 0;
    for (const f of payload?.files ?? []) {
      added += f.additions;
      removed += f.deletions;
      files++;
    }
    return { added, removed, files };
  });
</script>

<div class="crumbs">
  <a href={links.dashboard()}>Dashboard</a> /
  <a href={links.loop(loop)}>{loop}</a> /
  <a href={links.issue(loop, number)}>#{number}</a> / pr-diff
</div>

<h2>#{number} — PR diff</h2>

{#if error}<p class="error">{error}</p>{/if}
{#if loading && !payload}<p class="muted">Loading…</p>{/if}

{#if branchGone}
  <div class="card">
    <p>The PR's head branch is no longer available on the forge — it was likely deleted after the PR was merged, and the local clone-cache no longer has the commit either.</p>
    <p class="muted">
      <a href={links.issue(loop, number)}>Return to issue #{number}</a> for the PR link.
    </p>
  </div>
{/if}

{#if payload}
  <div class="card summary">
    <span class="badge accent">PR #{payload.number}</span>
    <span class="badge green">+{stats.added}</span>
    <span class="badge red">−{stats.removed}</span>
    <span class="muted">{stats.files} file{stats.files === 1 ? "" : "s"} changed</span>
    {#if payload.htmlURL}
      <a href={payload.htmlURL} target="_blank" rel="noreferrer">Open PR ↗</a>
    {/if}
  </div>
  <p class="muted branch-line">
    <code>{payload.baseBranch}</code> …
    <code>{payload.headBranch}</code>
    <span class="sha muted">({payload.mergeBaseSHA.slice(0, 7)}…{payload.headSHA.slice(0, 7)})</span>
  </p>

  {#if payload.files.length === 0}
    <div class="card">
      <p class="muted">No changes between the two branches.</p>
    </div>
  {/if}

  {#each payload.files as file (file.path)}
    {@const d = diffFor(file)}
    {@const expandedNow = isExpanded(file, d)}
    <div class="card file">
      <button class="file-head" type="button" onclick={() => toggle(file.path)}>
        <span class="chev" aria-hidden="true">{expandedNow ? "▾" : "▸"}</span>
        <span class="status" data-status={file.status}>{file.status}</span>
        <span class="path">
          {#if file.oldPath}<span class="muted">{file.oldPath} →</span> {/if}
          {file.path}
        </span>
        <span class="counts">
          <span class="badge green">+{file.additions}</span>
          <span class="badge red">−{file.deletions}</span>
          {#if file.binary}<span class="badge muted-badge">binary</span>{/if}
          {#if file.truncated}<span class="badge muted-badge">too large</span>{/if}
        </span>
      </button>

      {#if expandedNow}
        {#if file.binary}
          <p class="muted stub">Binary file — content not shown.</p>
        {:else if file.truncated}
          <p class="muted stub">File exceeds the server's inline size limit; diff hidden.</p>
        {:else if d.length === 0}
          <p class="muted stub">No textual change (empty diff).</p>
        {:else}
          <div class="diff" role="table" aria-label={"unified diff for " + file.path}>
            {#each d as line, i (i)}
              <div class="row {line.op}" role="row">
                <span class="gutter" role="cell" aria-hidden="true">
                  {line.op === "add" ? "+" : line.op === "del" ? "−" : " "}
                </span>
                <span class="text" role="cell">{line.text || " "}</span>
              </div>
            {/each}
          </div>
        {/if}
      {/if}
    </div>
  {/each}
{/if}

<style>
  /* Raw server errors (e.g. an unexpected 500 carrying git stderr) can be one
     long unbroken line; without wrapping they overflow the mobile viewport in
     a giant red wall — issue #876. */
  .error {
    overflow-wrap: anywhere;
    word-break: break-word;
  }
  .summary {
    display: flex;
    gap: 0.5rem;
    align-items: center;
    flex-wrap: wrap;
    margin-bottom: 0.5rem;
  }
  .branch-line {
    margin: 0 0 1rem;
  }
  .branch-line code {
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  }
  .sha {
    font-size: 0.9em;
    margin-left: 0.5rem;
  }
  .file {
    margin-top: 1rem;
    padding: 0;
    overflow: hidden;
  }
  .file-head {
    display: flex;
    gap: 0.5rem;
    align-items: center;
    flex-wrap: wrap;
    width: 100%;
    background: transparent;
    border: none;
    padding: 0.6rem 0.8rem;
    text-align: left;
    cursor: pointer;
    font: inherit;
    color: inherit;
  }
  .file-head:hover {
    background: color-mix(in srgb, currentColor 5%, transparent);
  }
  .chev {
    flex: 0 0 1rem;
    color: var(--muted, #777);
  }
  .status {
    flex: 0 0 1.4rem;
    text-align: center;
    font-weight: 600;
    color: var(--muted, #777);
  }
  .status[data-status="A"] {
    color: var(--green, #2fa46b);
  }
  .status[data-status="D"] {
    color: var(--red, #d94848);
  }
  .status[data-status="R"] {
    color: var(--amber, #b58900);
  }
  .path {
    flex: 1 1 auto;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 0.95em;
    word-break: break-all;
  }
  .counts {
    display: flex;
    gap: 0.3rem;
    align-items: center;
    flex-wrap: wrap;
  }
  .muted-badge {
    background: color-mix(in srgb, currentColor 10%, transparent);
    color: var(--muted, #777);
  }
  .stub {
    padding: 0.5rem 0.8rem;
    margin: 0;
    border-top: 1px solid color-mix(in srgb, currentColor 10%, transparent);
  }
  .diff {
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 0.85em;
    line-height: 1.4;
    overflow-x: auto;
    border-top: 1px solid color-mix(in srgb, currentColor 10%, transparent);
  }
  .diff .row {
    display: flex;
    gap: 0.5rem;
    padding: 0 0.4rem;
  }
  .diff .gutter {
    flex: 0 0 1.5rem;
    text-align: center;
    color: var(--muted, #777);
    user-select: none;
  }
  .diff .text {
    flex: 1 1 auto;
    white-space: pre-wrap;
    word-break: break-word;
    min-width: 0;
  }
  .diff .row.add {
    background: color-mix(in srgb, var(--green, #2fa46b) 15%, transparent);
  }
  .diff .row.del {
    background: color-mix(in srgb, var(--red, #d94848) 15%, transparent);
  }
  .diff .row.add .gutter {
    color: var(--green, #2fa46b);
  }
  .diff .row.del .gutter {
    color: var(--red, #d94848);
  }
</style>
