// Server configuration from GET /api/v1/server-info (#1546), loaded once per
// page; a failed load can be retried.
import { writable } from "svelte/store";

export type ServerInfo = { sshAliasPrefix?: string; sshAliasError?: string };

export type ServerInfoState =
  | { state: "loading" }
  | { state: "ok"; info: ServerInfo }
  | { state: "error"; error: string };

export const serverInfo = writable<ServerInfoState>({ state: "loading" });

let inFlight = false;
let loaded = false;

export function loadServerInfo(force = false): void {
  if (inFlight || (loaded && !force)) return;
  inFlight = true;
  serverInfo.set({ state: "loading" });
  fetch("/api/v1/server-info")
    .then((r) => (r.ok ? r.json() : Promise.reject(new Error(`${r.status} ${r.statusText}`))))
    .then((info: ServerInfo) => {
      loaded = true;
      serverInfo.set({ state: "ok", info });
    })
    .catch((e: unknown) => serverInfo.set({ state: "error", error: e instanceof Error ? e.message : String(e) }))
    .finally(() => {
      inFlight = false;
    });
}
