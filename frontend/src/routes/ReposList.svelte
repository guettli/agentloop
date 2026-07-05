<script lang="ts">
  import { onMount } from "svelte";
  import {
    api,
    ApiError,
    type RepoConfigView,
  } from "../lib/api/client";
  import { links, navigate } from "../lib/router";
  import AddRepo from "./AddRepo.svelte";

  let repos = $state<RepoConfigView[]>([]);
  let promptCounts = $state<Record<string, number>>({});
  let error = $state<string | null>(null);
  let unavailable = $state(false);
  let loading = $state(true);
  let showAdd = $state(false);

  async function load() {
    loading = true;
    try {
      const list = await api.listRepos();
      repos = list;
      error = null;
      unavailable = false;
      // Prompt counts are on a per-repo endpoint; fan out in parallel so the
      // list still renders quickly when a daemon holds many repos.
      const counts: Record<string, number> = {};
      await Promise.all(
        list.map(async (r) => {
          try {
            const prompts = await api.listRepoPrompts(r.name);
            counts[r.name] = prompts.length;
          } catch {
            counts[r.name] = -1;
          }
        }),
      );
      promptCounts = counts;
    } catch (e) {
      if (e instanceof ApiError && e.status === 503 && e.code === "config-db-not-configured") {
        unavailable = true;
        error = null;
      } else {
        error = e instanceof Error ? e.message : String(e);
      }
    } finally {
      loading = false;
    }
  }

  onMount(load);
</script>

<div class="crumbs"><a href={links.dashboard()}>Dashboard</a> / repos</div>
<div class="row" style="justify-content:space-between;align-items:center">
  <h2 style="margin:0">Repos</h2>
  {#if !unavailable}
    <button type="button" class="primary" onclick={() => (showAdd = true)}>
      New repo
    </button>
  {/if}
</div>

{#if unavailable}
  <div class="card">
    <p class="muted">
      Config DB not configured on this server. Start the daemon with
      <code>--config-db</code> to edit repo configuration from the browser.
    </p>
  </div>
{:else}
  {#if error}<p class="error">{error}</p>{/if}
  {#if loading && repos.length === 0}<p class="muted">Loading…</p>{/if}

  {#if repos.length > 0}
    <table>
      <thead>
        <tr><th>Name</th><th>Repo URL</th><th>Prompts</th></tr>
      </thead>
      <tbody>
        {#each repos as repo (repo.name)}
          {@const count = promptCounts[repo.name]}
          <tr class="clickable" onclick={() => navigate(links.repo(repo.name))}>
            <td><a href={links.repo(repo.name)}>{repo.name}</a></td>
            <td class="muted">{repo.identity.repoURL || "—"}</td>
            <td class="muted">
              {#if count === undefined}
                <span class="muted">…</span>
              {:else if count < 0}
                <span class="muted">?</span>
              {:else}
                {count}
              {/if}
            </td>
          </tr>
        {/each}
      </tbody>
    </table>
  {:else if !loading}
    <p class="muted">No repos configured.</p>
  {/if}
{/if}

{#if showAdd}
  <AddRepo
    oncancel={() => (showAdd = false)}
    oncreated={(created) => {
      showAdd = false;
      navigate(links.repo(created.name));
    }}
  />
{/if}
