<script lang="ts">
  import { onMount } from "svelte";
  import { route, links, navigate } from "./lib/router";
  import { meState, refreshMe, forgeConnected } from "./lib/state.svelte";
  import {
    refreshRateLimits,
    startRateLimitsSubscription,
  } from "./lib/rateLimits.svelte";
  import { api } from "./lib/api/client";
  import { refreshClaudeAuth } from "./lib/claudeAuth.svelte";
  import { refreshAgentQuota } from "./lib/agentQuota.svelte";
  import { refreshForgeAuth } from "./lib/forgeAuth.svelte";
  import { refreshReviewHolds } from "./lib/reviewHold.svelte";
  import ForgeConnect from "./lib/ForgeConnect.svelte";
  import RateLimitBanner from "./lib/RateLimitBanner.svelte";
  import ClaudeAuthBanner from "./lib/ClaudeAuthBanner.svelte";
  import AgentQuotaBanner from "./lib/AgentQuotaBanner.svelte";
  import ForgeAuthBanner from "./lib/ForgeAuthBanner.svelte";
  import ReviewHoldBanner from "./lib/ReviewHoldBanner.svelte";
  import SSEStatus from "./lib/SSEStatus.svelte";
  import Dashboard from "./routes/Dashboard.svelte";
  import ForgeAPIBudget from "./routes/ForgeAPIBudget.svelte";
  import Reconnect from "./routes/Reconnect.svelte";
  import Changelog from "./routes/Changelog.svelte";
  import CLILogin from "./routes/CLILogin.svelte";
  import LoopIssues from "./routes/LoopIssues.svelte";
  import LoopTokens from "./routes/LoopTokens.svelte";
  import NewIssue from "./routes/NewIssue.svelte";
  import LoopHealth from "./routes/LoopHealth.svelte";
  import StatsRuns from "./routes/StatsRuns.svelte";
  import IssueDetail from "./routes/IssueDetail.svelte";
  import IssueChat from "./routes/IssueChat.svelte";
  import PlanDiff from "./routes/PlanDiff.svelte";
  import PRDiff from "./routes/PRDiff.svelte";
  import RunDetail from "./routes/RunDetail.svelte";
  import RunLogs from "./routes/RunLogs.svelte";
  import ReposList from "./routes/ReposList.svelte";
  import RepoDetail from "./routes/RepoDetail.svelte";
  import RepoChat from "./routes/RepoChat.svelte";
  import Login from "./routes/Login.svelte";

  let showConnect = $state(false);

  refreshMe();

  // The forge rate-limit banner is daemon-wide, so it lives in the shell —
  // every authenticated view sees it. The SSE subscription stays open for
  // the app's lifetime; the initial refresh seeds the snapshot.
  onMount(() => {
    refreshRateLimits();
    // Seed the Claude-auth banner. The token is checked once on load (and
    // refreshed by the Reconnect page); an expiry surfaces on the next load
    // or when a run fails, which is soon enough for a self-service reconnect.
    refreshClaudeAuth();
    // Seed the Anthropic-quota banner (issue #909). Unlike auth, this state
    // clears on its own when the quota resets, so AgentQuotaBanner also
    // polls periodically to appear when a new hit lands and disappear when
    // every cooldown has cleared.
    refreshAgentQuota();
    // Seed the forge-token banner (issue #973). Like the quota banner it polls
    // periodically (ForgeAuthBanner) so a 401/expiry outage appears and clears
    // without a reload.
    refreshForgeAuth();
    // Seed the parked-review-lane banner; ReviewHoldBanner polls thereafter.
    refreshReviewHolds();
    return startRateLimitsSubscription();
  });

  // Action views (IssueDetail) ask the shell to open the connect modal when the
  // user tries to act without a connected forge identity.
  $effect(() => {
    const open = () => (showConnect = true);
    window.addEventListener("open-forge-connect", open);
    return () => window.removeEventListener("open-forge-connect", open);
  });

  // Intercept same-origin anchor clicks so clean URLs don't trigger a full page
  // reload. Modifier-click, target=_blank, and external links are left alone.
  function onWindowClick(e: MouseEvent) {
    if (e.defaultPrevented) return;
    if (e.button !== 0) return;
    if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
    const a = (e.target as Element | null)?.closest("a");
    if (!a) return;
    if (a.target && a.target !== "_self") return;
    if (a.hasAttribute("download")) return;
    const href = a.getAttribute("href");
    if (!href || href.startsWith("#")) return;
    const url = new URL(a.href);
    if (url.origin !== location.origin) return;
    e.preventDefault();
    navigate(url.pathname + url.search + url.hash);
  }

  async function logout() {
    await api.logout();
    location.reload();
  }
</script>

<svelte:window onclick={onWindowClick} />

<SSEStatus />
<RateLimitBanner />
<ClaudeAuthBanner />
<AgentQuotaBanner />
<ForgeAuthBanner />
<ReviewHoldBanner />

<header class="topbar">
  <a class="brand" href={links.dashboard()}>AgentLoop</a>
  {#if meState.loaded && meState.me}
    <a href={links.repos()}>Repos</a>
  {/if}
  {#if meState.loaded && meState.me}
    <a href={links.changelog()}>Changelog</a>
  {/if}
  {#if meState.loaded && meState.me}
    <!-- The CI trace viewer is server-rendered HTML from otelhouseview's
         ciview, served by the Go binary at /ci/. Like Explore below it is not
         an SPA route, so this is a real navigation. It was previously reachable
         only by pasting a trace id from a CI run summary. -->
    <a href="/ci/">CI</a>
  {/if}
  {#if meState.loaded && meState.me}
    <!-- The query workbench is otelhouseview's own SPA, mounted by the Go
         binary at /explore. It is a separate app, not an SPA route, so this is
         a real navigation — same reasoning as the Docs link below. -->
    <a href="/explore/">Explore</a>
  {/if}
  <!-- Docs are served by the Go binary at /docs, not an SPA route. target=_blank
       opens them in a new tab, which the window click interceptor leaves alone
       (it only hijacks same-tab, same-origin anchors). -->
  <a href="/docs" target="_blank" rel="noopener">Docs ↗</a>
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
  {:else if $route.name === "forge-api"}
    <ForgeAPIBudget />
  {:else if $route.name === "reconnect"}
    <Reconnect />
  {:else if $route.name === "loop"}
    <LoopIssues loop={$route.loop} />
  {:else if $route.name === "loop-new-issue"}
    <NewIssue loop={$route.loop} />
  {:else if $route.name === "loop-tokens"}
    <LoopTokens loop={$route.loop} />
  {:else if $route.name === "loop-health"}
    <LoopHealth loop={$route.loop} />
  {:else if $route.name === "stats-runs"}
    <StatsRuns />
  {:else if $route.name === "changelog"}
    <Changelog />
  {:else if $route.name === "cli-login"}
    <CLILogin />
  {:else if $route.name === "repos"}
    <ReposList />
  {:else if $route.name === "repo"}
    <RepoDetail repo={$route.repo} />
  {:else if $route.name === "repo-chat"}
    <RepoChat repo={$route.repo} chatId={$route.chatId} />
  {:else if $route.name === "issue"}
    <IssueDetail loop={$route.loop} number={$route.number} />
  {:else if $route.name === "issue-chat"}
    <IssueChat loop={$route.loop} number={$route.number} />
  {:else if $route.name === "plan-diff"}
    <PlanDiff loop={$route.loop} number={$route.number} />
  {:else if $route.name === "pr-diff"}
    <PRDiff loop={$route.loop} number={$route.number} />
  {:else if $route.name === "run"}
    <RunDetail loop={$route.loop} number={$route.number} run={$route.run} />
  {:else if $route.name === "run-logs"}
    <RunLogs loop={$route.loop} number={$route.number} run={$route.run} />
  {/if}
</main>

{#if showConnect}
  <ForgeConnect onclose={() => (showConnect = false)} />
{/if}
