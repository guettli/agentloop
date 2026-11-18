// Tiny History API router. Clean URLs like `/loops/agentloop` keep `#` free for
// in-page anchors; the Go server (internal/webui/server.go) routes the SPA's
// owned prefixes to handleSPAIndex so a deep link or refresh always boots the
// SPA at the right view.

import { writable } from "svelte/store";

export type Route =
  | { name: "dashboard" }
  | { name: "forge-api" }
  | { name: "reconnect" }
  | { name: "loop"; loop: string }
  | { name: "loop-new-issue"; loop: string }
  | { name: "loop-tokens"; loop: string }
  | { name: "loop-health"; loop: string }
  | { name: "stats-runs" }
  | { name: "changelog" }
  | { name: "cli-login" }
  | { name: "repos" }
  | { name: "repo"; repo: string }
  | { name: "repo-chat"; repo: string; chatId?: string }
  | { name: "issue"; loop: string; number: number }
  | { name: "plan-diff"; loop: string; number: number }
  | { name: "pr-diff"; loop: string; number: number }
  | { name: "issue-chat"; loop: string; number: number }
  | { name: "run"; loop: string; number: number; run: string }
  | { name: "run-logs"; loop: string; number: number; run: string };

function parse(pathname: string): Route {
  const parts = pathname.split("/").filter(Boolean).map(decodeURIComponent);
  if (parts[0] === "forge-api") {
    return { name: "forge-api" };
  }
  if (parts[0] === "reconnect") {
    return { name: "reconnect" };
  }
  if (parts[0] === "stats" && parts[1] === "runs") {
    return { name: "stats-runs" };
  }
  if (parts[0] === "changelog") {
    return { name: "changelog" };
  }
  if (parts[0] === "cli-login") {
    return { name: "cli-login" };
  }
  if (parts[0] === "repos" && !parts[1]) {
    return { name: "repos" };
  }
  if (parts[0] === "repos" && parts[1] && parts[2] === "chat") {
    return { name: "repo-chat", repo: parts[1], chatId: parts[3] };
  }
  if (parts[0] === "repos" && parts[1]) {
    return { name: "repo", repo: parts[1] };
  }
  if (parts[0] === "loops" && parts[1] && parts[2] === "new") {
    return { name: "loop-new-issue", loop: parts[1] };
  }
  if (parts[0] === "loops" && parts[1] && parts[2] === "tokens") {
    return { name: "loop-tokens", loop: parts[1] };
  }
  if (parts[0] === "loops" && parts[1] && parts[2] === "health") {
    return { name: "loop-health", loop: parts[1] };
  }
  if (parts[0] === "loops" && parts[1]) {
    return { name: "loop", loop: parts[1] };
  }
  if (parts[0] === "issues" && parts[1] && parts[2]) {
    const n = Number(parts[2]);
    if (Number.isFinite(n)) {
      if (parts[3] === "plan-diff") {
        return { name: "plan-diff", loop: parts[1], number: n };
      }
      if (parts[3] === "pr-diff") {
        return { name: "pr-diff", loop: parts[1], number: n };
      }
      if (parts[3] === "chat") {
        return { name: "issue-chat", loop: parts[1], number: n };
      }
      if (parts[3] === "runs" && parts[4]) {
        if (parts[5] === "logs") {
          return { name: "run-logs", loop: parts[1], number: n, run: parts[4] };
        }
        return { name: "run", loop: parts[1], number: n, run: parts[4] };
      }
      return { name: "issue", loop: parts[1], number: n };
    }
  }
  return { name: "dashboard" };
}

// Redirect bookmarks from the old hash-based URLs (e.g. `/#/loops/foo`) to the
// clean History API equivalent so existing links keep working. Done before the
// store is initialised so the first read sees the rewritten pathname.
if (location.hash.startsWith("#/")) {
  history.replaceState({}, "", location.hash.slice(1) || "/");
}

export const route = writable<Route>(parse(location.pathname));

// Back/forward navigation fires popstate; hashchange would only fire for the
// in-page anchor case we now leave to the browser.
window.addEventListener("popstate", () => route.set(parse(location.pathname)));

// pushState updates the address bar but, unlike a real navigation or an
// `<a href="#foo">` click, never scrolls to the target anchor. Nudge it
// manually. Target pages often render after an async fetch (e.g. IssueDetail),
// so the element may not exist yet — retry on requestAnimationFrame for a
// bounded window, then give up silently and stay at the top.
function scrollToHash(id: string) {
  let frames = 40;
  const tick = () => {
    const el = document.getElementById(id);
    if (el) {
      el.scrollIntoView({ block: "start" });
      return;
    }
    if (frames-- > 0) requestAnimationFrame(tick);
  };
  requestAnimationFrame(tick);
}

// navigate pushes a new history entry and updates the store. pushState does not
// fire popstate, so the store is updated manually.
export function navigate(to: string) {
  history.pushState({}, "", to);
  route.set(parse(location.pathname));
  const id = to.slice(to.indexOf("#") + 1);
  if (to.includes("#") && id) scrollToHash(id);
}

export const links = {
  dashboard: () => "/",
  forgeAPI: () => "/forge-api",
  // returnTo is a same-origin path (e.g. `/loops/foo`) the reconnect page
  // navigates to on success. Passed as a query parameter so a bookmark to
  // `/reconnect` still works without one — see Reconnect.svelte for the
  // validation that rejects off-origin redirects.
  reconnect: (returnTo?: string) =>
    returnTo ? `/reconnect?return=${encodeURIComponent(returnTo)}` : "/reconnect",
  loop: (loop: string) => `/loops/${encodeURIComponent(loop)}`,
  newIssue: (loop: string) => `/loops/${encodeURIComponent(loop)}/new`,
  loopTokens: (loop: string) => `/loops/${encodeURIComponent(loop)}/tokens`,
  loopHealth: (loop: string) => `/loops/${encodeURIComponent(loop)}/health`,
  statsRuns: () => "/stats/runs",
  changelog: () => "/changelog",
  repos: () => "/repos",
  repo: (repo: string) => `/repos/${encodeURIComponent(repo)}`,
  repoChat: (repo: string, chatId?: string) =>
    chatId
      ? `/repos/${encodeURIComponent(repo)}/chat/${encodeURIComponent(chatId)}`
      : `/repos/${encodeURIComponent(repo)}/chat`,
  issue: (loop: string, n: number) => `/issues/${encodeURIComponent(loop)}/${n}`,
  planDiff: (loop: string, n: number) => `/issues/${encodeURIComponent(loop)}/${n}/plan-diff`,
  issueChat: (loop: string, n: number) => `/issues/${encodeURIComponent(loop)}/${n}/chat`,
  prDiff: (loop: string, n: number) => `/issues/${encodeURIComponent(loop)}/${n}/pr-diff`,
  run: (loop: string, n: number, run: string) =>
    `/issues/${encodeURIComponent(loop)}/${n}/runs/${encodeURIComponent(run)}`,
  runLogs: (loop: string, n: number, run: string) =>
    `/issues/${encodeURIComponent(loop)}/${n}/runs/${encodeURIComponent(run)}/logs`,
};
