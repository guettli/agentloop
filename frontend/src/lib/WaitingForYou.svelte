<script lang="ts">
  // "Waiting for you" view (issue #1037): the issues whose next move is a
  // human's, in three ordered sections — NeedSupervisor first, then PRs ready
  // to merge, then the remaining issues waiting for a human. The backend orders
  // the first two sections oldest-activity first and the "Waiting for human"
  // section newest-first (issue #1124); this view renders each in the order it
  // receives them. Inlined at the top of the dashboard (cross-repo, with a repo
  // filter) and at the top of each repo page (scoped to that repo via the
  // `repo` prop, no filter).
  import type { WaitingForYouView, WaitingRow } from "./api/client";
  import { links, navigate } from "./router";
  import { statusOf } from "./issueStatus";

  let { view, repo }: { view: WaitingForYouView | null | undefined; repo?: string } =
    $props();

  // Repo filter state — only used on the cross-repo (dashboard) variant. On a
  // repo page the `repo` prop pins the filter and the control is hidden.
  let selectedRepo = $state<string>("");
  const activeRepo = $derived(repo ?? selectedRepo);

  // Repo options come from the counts map so the dropdown lists every repo
  // that currently has something waiting (plus "All repos").
  const repoOptions = $derived(
    Object.keys(view?.counts ?? {})
      .filter((name) => (view?.counts?.[name] ?? 0) > 0)
      .sort(),
  );

  function filterRows(rows: WaitingRow[] | undefined): WaitingRow[] {
    const list = rows ?? [];
    return activeRepo ? list.filter((r) => r.loop === activeRepo) : list;
  }

  const needSupervisor = $derived(filterRows(view?.needSupervisor));
  const prsReady = $derived(filterRows(view?.prsReady));
  const waitingHuman = $derived(filterRows(view?.waitingHuman));
  const totalShown = $derived(
    needSupervisor.length + prsReady.length + waitingHuman.length,
  );

  // prBadgeClass mirrors the helper in Dashboard.svelte / LoopIssues.svelte so
  // open/merged/closed PRs read the same colour everywhere (issue #926).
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

  type Section = { key: string; title: string; rows: WaitingRow[] };
  const sections = $derived<Section[]>([
    { key: "supervisor", title: "Needs supervisor", rows: needSupervisor },
    { key: "prs-ready", title: "PRs ready to merge", rows: prsReady },
    { key: "waiting-human", title: "Waiting for human", rows: waitingHuman },
  ]);
</script>

<div class="card waiting" style="margin-bottom:1rem">
  <div class="row" style="align-items:baseline;gap:0.75rem">
    <h3 style="margin:0;margin-right:auto">Waiting for you</h3>
    {#if !repo && repoOptions.length > 0}
      <label class="inline">
        Repo:
        <select bind:value={selectedRepo} aria-label="Filter by repo">
          <option value="">All repos</option>
          {#each repoOptions as name (name)}
            <option value={name}>{name}</option>
          {/each}
        </select>
      </label>
    {/if}
  </div>

  {#if totalShown === 0}
    <p class="muted" style="margin:0.5rem 0 0">Nothing is waiting for you 🎉</p>
  {:else}
    {#each sections as section (section.key)}
      {#if section.rows.length > 0}
        <div class="section">
          <h4>{section.title} <span class="count">{section.rows.length}</span></h4>
          <table class="waiting-table">
            <thead>
              <tr>
                {#if !repo}<th>Repo</th>{/if}
                <th>#</th>
                <th>Issue</th>
                <th>PR</th>
                <th>Status</th>
                <th>Latest run</th>
              </tr>
            </thead>
            <tbody>
              {#each section.rows as r (r.loop + "#" + r.number)}
                {@const st = statusOf(r)}
                <tr
                  class="clickable"
                  onclick={() => navigate(links.issue(r.loop, r.number))}
                >
                  {#if !repo}
                    <td>
                      <a
                        class="badge accent"
                        href={links.loop(r.loop)}
                        onclick={(e) => e.stopPropagation()}
                      >{r.loop}</a>
                    </td>
                  {/if}
                  <td>{r.number}</td>
                  <td>
                    <a
                      class="title"
                      href={links.issue(r.loop, r.number)}
                      onclick={(e) => e.stopPropagation()}
                    >{r.title || r.prompt || `Issue #${r.number}`}</a>
                  </td>
                  <td class="pr-cell">
                    {#if r.planPRNumber}
                      <a
                        href={r.planPRURL}
                        class="badge {prBadgeClass(r.planPRState)} pr-badge"
                        target="_blank"
                        rel="noopener"
                        onclick={(e) => e.stopPropagation()}
                        title={r.planPRState ? `plan PR #${r.planPRNumber} — ${r.planPRState}` : `plan PR #${r.planPRNumber} — state not yet mirrored`}
                      >plan #{r.planPRNumber}{#if r.planPRState} · {r.planPRState}{/if}</a>
                    {/if}
                    {#if r.codePRNumber}
                      <a
                        href={r.codePRURL}
                        class="badge {prBadgeClass(r.codePRState)} pr-badge"
                        target="_blank"
                        rel="noopener"
                        onclick={(e) => e.stopPropagation()}
                        title={r.codePRState ? `code PR #${r.codePRNumber} — ${r.codePRState}` : `code PR #${r.codePRNumber} — state not yet mirrored`}
                      >code #{r.codePRNumber}{#if r.codePRState} · {r.codePRState}{/if}</a>
                    {/if}
                    {#if !r.planPRNumber && !r.codePRNumber}<span class="muted">—</span>{/if}
                  </td>
                  <td>
                    <span class="badge {st.cls}" title={st.detail || ""}>{st.label}</span>
                  </td>
                  <td class="muted">
                    {r.hasLatestRun ? new Date(r.latestRunStart).toLocaleString() : "—"}
                  </td>
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      {/if}
    {/each}
  {/if}
</div>

<style>
  .waiting h3 {
    margin-top: 0;
  }
  .waiting .inline {
    display: inline-flex;
    align-items: center;
    gap: 0.3rem;
    font-size: 0.9rem;
  }
  .section {
    margin-top: 0.75rem;
  }
  .section h4 {
    margin: 0 0 0.35rem;
    font-size: 0.95rem;
  }
  .section .count {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    min-width: 1.1rem;
    height: 1.1rem;
    padding: 0 0.3rem;
    margin-left: 0.25rem;
    border-radius: 999px;
    font-size: 0.72rem;
    font-weight: 700;
    background: #f2c200;
    color: #3a2f00;
    vertical-align: middle;
  }
  .waiting-table {
    width: 100%;
    border-collapse: collapse;
  }
  .waiting-table th,
  .waiting-table td {
    text-align: left;
    padding: 0.35rem 0.5rem;
    border-bottom: 1px solid var(--border, #e1e1e3);
    vertical-align: middle;
  }
  .waiting-table tr.clickable {
    cursor: pointer;
  }
  .waiting-table tr.clickable:hover {
    background: var(--panel, #f6f6f7);
  }
  .waiting-table .title {
    color: inherit;
    text-decoration: none;
    font-weight: 600;
  }
  .waiting-table .title:hover {
    text-decoration: underline;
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
