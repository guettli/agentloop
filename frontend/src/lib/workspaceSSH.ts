import type { Workspace } from "./api/client";

// sshConfig is the ~/.ssh/config block for a workspace of repo (#1516 B2).
// Workspace names are unique, so accept-new pins each workspace's host key
// under its own name.
export function sshConfig(repo: string, ws: Workspace): string {
  return [
    `Host ${ws.name}`,
    `  User ${ws.sshUser ?? "<login>"}`,
    `  ProxyCommand agentloop ssh-proxy --server ${location.origin} ${repo} ${ws.name}`,
    `  StrictHostKeyChecking accept-new`,
    `  UserKnownHostsFile ~/.ssh/known_hosts_agentloop`,
    `  ServerAliveInterval 30`,
  ].join("\n");
}
