<script lang="ts">
  import { onMount } from "svelte";
  import { api, type ChangelogView } from "../lib/api/client";
  import { links } from "../lib/router";

  let view = $state<ChangelogView | null>(null);
  let error = $state<string | null>(null);
  let loading = $state(true);

  async function load() {
    loading = true;
    try {
      view = await api.getChangelog();
      error = null;
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    } finally {
      loading = false;
    }
  }

  onMount(load);

  // fmtInstalledAt: ISO string → "YYYY-MM-DD HH:MM UTC" (matches the
  // formatting the stats-runs page uses for consistency).
  function fmtInstalledAt(iso: string): string {
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return "—";
    return d.toISOString().replace("T", " ").slice(0, 16) + " UTC";
  }

  // fmtCommitDate: git log's ISO-8601 timestamp keeps the author's local
  // offset — render just the date so the table stays scannable.
  function fmtCommitDate(iso: string): string {
    return iso ? iso.slice(0, 10) : "";
  }

  function shortSHA(sha: string): string {
    return sha.length > 12 ? sha.slice(0, 12) : sha;
  }

  function commitURL(repoURL: string, sha: string): string {
    return `${repoURL}/commit/${sha}`;
  }

  function prURL(repoURL: string, pr: number): string {
    return `${repoURL}/pull/${pr}`;
  }

  // subjectWithoutPR strips the trailing `(#N)` when a pr link is rendered
  // separately, so the same information is not duplicated on the row.
  function subjectWithoutPR(subject: string, pr: number | undefined): string {
    if (!pr) return subject;
    return subject.replace(/\s*\(#\d+\)\s*$/, "");
  }

  // commitTitles maps a full commit SHA to its subject (first line) from the
  // embedded changelog, so the install-history table can show a title next to
  // each SHA. Commits older than the embedded window (~100 entries) are absent.
  const commitTitles = $derived(
    new Map((view?.commits ?? []).map((c) => [c.sha, c.subject])),
  );

  function commitTitle(sha: string): string {
    return commitTitles.get(sha) ?? "—";
  }
</script>

<div class="crumbs"><a href={links.dashboard()}>Dashboard</a> / changelog</div>
<h2>Changelog</h2>
<p class="muted">
  The last commits baked into this image, plus the history of which commit was
  live at what time on this deployment. See issue
  <a href="https://github.com/guettli/agentloop/issues/864" target="_blank" rel="noopener">#864</a>.
</p>

{#if error}<p class="error">{error}</p>{/if}
{#if loading && !view}<p class="muted">Loading…</p>{/if}

{#if view}
  <div class="card">
    <h3>Installations</h3>
    <p class="muted">
      Currently running <b>{view.current.version}</b>{#if view.current.commitShort}
        (<a href={commitURL(view.repoURL, view.current.commit)} target="_blank" rel="noopener"
          ><code>{view.current.commitShort}</code></a>){/if}.
      Each container image update appends a new row; a container restart on the same
      image is a no-op.
    </p>
    {#if view.installs.length === 0}
      <p class="muted">
        No install history recorded yet — the daemon writes the first row on
        the next restart.
      </p>
    {:else}
      <table>
        <thead>
          <tr>
            <th>Installed at</th>
            <th>Commit title</th>
            <th>Version</th>
            <th>Commit</th>
            <th>Host</th>
          </tr>
        </thead>
        <tbody>
          {#each view.installs as e (e.firstSeenAt + "-" + e.commit)}
            <tr>
              <td>{fmtInstalledAt(e.firstSeenAt)}</td>
              <td class="title">{commitTitle(e.commit)}</td>
              <td>{e.version || "—"}</td>
              <td>
                {#if e.commit}
                  <a href={commitURL(view.repoURL, e.commit)} target="_blank" rel="noopener"
                    ><code>{shortSHA(e.commit)}</code></a>
                {:else}
                  —
                {/if}
              </td>
              <td>{e.host || "—"}</td>
            </tr>
          {/each}
        </tbody>
      </table>
    {/if}
  </div>

  <div class="card">
    <h3>Commits ({view.commits.length})</h3>
    {#if view.commits.length === 0}
      <p class="muted">
        This image was built without a full git checkout, so the embedded
        changelog is empty. See <code>scripts/dump-changelog.sh</code>.
      </p>
    {:else}
      <ul class="commits">
        {#each view.commits as c (c.sha)}
          <li>
            <div class="row">
              <span class="date">{fmtCommitDate(c.date)}</span>
              <span class="subject">{subjectWithoutPR(c.subject, c.pr)}</span>
              {#if c.pr}
                <a class="pr" href={prURL(view.repoURL, c.pr)} target="_blank" rel="noopener"
                  >#{c.pr}</a>
              {/if}
              <a class="diff" href={commitURL(view.repoURL, c.sha)} target="_blank" rel="noopener"
                >diff</a>
            </div>
            {#if c.body.trim()}
              <details>
                <summary class="muted">details</summary>
                <pre>{c.body}</pre>
              </details>
            {/if}
          </li>
        {/each}
      </ul>
    {/if}
  </div>
{/if}

<style>
  .commits {
    list-style: none;
    padding: 0;
    margin: 0;
  }
  .commits li {
    padding: 0.4rem 0;
    border-bottom: 1px solid var(--border, #eee);
  }
  .commits li:last-child {
    border-bottom: none;
  }
  .row {
    display: flex;
    gap: 0.6rem;
    align-items: baseline;
    flex-wrap: wrap;
  }
  .date {
    color: var(--muted, #777);
    font-variant-numeric: tabular-nums;
    min-width: 6em;
  }
  .subject {
    flex: 1;
    min-width: 0;
  }
  .pr,
  .diff {
    font-size: 0.9em;
  }
  details {
    margin-top: 0.25rem;
    margin-left: 6.6em;
  }
  details summary {
    cursor: pointer;
    font-size: 0.85em;
  }
  details pre {
    white-space: pre-wrap;
    background: var(--code-bg, #f6f8fa);
    padding: 0.5rem 0.75rem;
    border-radius: 4px;
    font-size: 0.85em;
    margin: 0.25rem 0 0;
  }
</style>
