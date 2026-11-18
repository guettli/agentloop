// Server configuration from GET /api/v1/server-info (#1546), loaded once.
import { writable } from "svelte/store";

export type ServerInfo = { version: string; sshAliasPrefix?: string; sshAliasError?: string };

export const serverInfo = writable<ServerInfo | null>(null);

let started = false;

export function loadServerInfo(): void {
  if (started) return;
  started = true;
  fetch("/api/v1/server-info", { credentials: "include" })
    .then((r) => (r.ok ? r.json() : Promise.reject(new Error(r.statusText))))
    .then((info: ServerInfo) => serverInfo.set(info))
    .catch(() => {
      started = false; // retry on the next caller
    });
}
