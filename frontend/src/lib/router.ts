// Tiny hash-based router. Hash routing keeps the SPA a single static file with
// no server-side route config: every navigable URL is `/#/...`, so the Go
// embed only ever serves `/` and `/assets/*`.

import { writable } from "svelte/store";

export type Route =
  | { name: "dashboard" }
  | { name: "loop"; loop: string }
  | { name: "issue"; loop: string; number: number };

function parse(hash: string): Route {
  const path = hash.replace(/^#/, "").replace(/^\/+/, "");
  const parts = path.split("/").filter(Boolean).map(decodeURIComponent);
  if (parts[0] === "loops" && parts[1]) {
    return { name: "loop", loop: parts[1] };
  }
  if (parts[0] === "issues" && parts[1] && parts[2]) {
    const n = Number(parts[2]);
    if (Number.isFinite(n)) return { name: "issue", loop: parts[1], number: n };
  }
  return { name: "dashboard" };
}

export const route = writable<Route>(parse(location.hash));

window.addEventListener("hashchange", () => route.set(parse(location.hash)));

// navigate writes the hash; the hashchange listener updates the store.
export function navigate(to: string) {
  location.hash = to;
}

export const links = {
  dashboard: () => "#/",
  loop: (loop: string) => `#/loops/${encodeURIComponent(loop)}`,
  issue: (loop: string, n: number) => `#/issues/${encodeURIComponent(loop)}/${n}`,
};
