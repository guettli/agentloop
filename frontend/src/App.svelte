<script lang="ts">
  import { route, links } from "./lib/router";
  import { meState, refreshMe, forgeConnected } from "./lib/state.svelte";
  import { api } from "./lib/api/client";
  import ForgeConnect from "./lib/ForgeConnect.svelte";
  import Dashboard from "./routes/Dashboard.svelte";
  import LoopIssues from "./routes/LoopIssues.svelte";
  import IssueDetail from "./routes/IssueDetail.svelte";
  import Login from "./routes/Login.svelte";

  let showConnect = $state(false);

  refreshMe();

  // Action views (IssueDetail) ask the shell to open the connect modal when the
  // user tries to act without a connected forge identity.
  $effect(() => {
    const open = () => (showConnect = true);
    window.addEventListener("open-forge-connect", open);
    return () => window.removeEventListener("open-forge-connect", open);
  });

  async function logout() {
    await api.logout();
    location.reload();
  }
</script>

<header class="topbar">
  <a class="brand" href={links.dashboard()}>AgentLoop</a>
  <span class="spacer"></span>
  {#if meState.loaded}
    {#if meState.me}
      <span class="muted">{meState.me.agentloopUser}</span>
      {#if forgeConnected()}
        <span class="badge green" title={`forge: ${meState.me.forge?.login}@${meState.me.forge?.domain}`}>
          forge: {meState.me.forge?.login}
        </span>
        <button onclick={() => (showConnect = true)}>Reconnect</button>
      {:else}
        <button class="primary" onclick={() => (showConnect = true)}>Connect forge</button>
      {/if}
      <button onclick={logout}>Log out</button>
    {:else}
      <span class="badge red">not signed in</span>
    {/if}
  {/if}
</header>

<main>
  {#if meState.loaded && !meState.me}
    <Login />
  {:else if $route.name === "dashboard"}
    <Dashboard />
  {:else if $route.name === "loop"}
    <LoopIssues loop={$route.loop} />
  {:else if $route.name === "issue"}
    <IssueDetail loop={$route.loop} number={$route.number} />
  {/if}
</main>

{#if showConnect}
  <ForgeConnect onclose={() => (showConnect = false)} />
{/if}
