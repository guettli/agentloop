import type { Workspace } from "./api/client";

// workspaceFolder is the repo checkout in a workspace Pod
// (internal/k8s workspaceCloneDir).
export const workspaceFolder = "/data/workspace";

// sshAliasPrefix starts the host aliases the wildcard block below matches
// (`agentloop ssh-proxy --host-alias`, #1516 B4).
export const sshAliasPrefix = "agentloop";

// sshSetupConfig is the one ~/.ssh/config block that serves every workspace
// of this daemon: ssh passes the alias as typed (%n), agentloop--<repo>--<ws>,
// and the proxy reads repo and workspace from it. Workspace names are unique,
// so accept-new pins each workspace's host key under its own alias.
export function sshSetupConfig(): string {
  return [
    `Host ${sshAliasPrefix}--*`,
    `  ProxyCommand agentloop ssh-proxy --server ${location.origin} --host-alias %n`,
    `  StrictHostKeyChecking accept-new`,
    `  UserKnownHostsFile ~/.ssh/known_hosts_agentloop`,
    `  ServerAliveInterval 30`,
  ].join("\n");
}

// sshAlias is the workspace's host alias, or null when the repo name cannot
// be part of an ssh host name (the per-workspace block below still works).
export function sshAlias(repo: string, ws: Workspace): string | null {
  if (!/^[A-Za-z0-9._-]+$/.test(repo) || !/^[a-z0-9-]+$/.test(ws.name) || ws.name.includes("--")) return null;
  return `${sshAliasPrefix}--${repo}--${ws.name}`;
}

// sshTarget is what `ssh` takes: <login>@<alias>.
export function sshTarget(repo: string, ws: Workspace): string | null {
  const alias = sshAlias(repo, ws);
  return alias && ws.sshUser ? `${ws.sshUser}@${alias}` : null;
}

// vscodeLink opens the workspace's checkout in VS Code through Remote-SSH,
// relying on the wildcard block; the link only names a host, it changes no
// configuration.
export function vscodeLink(repo: string, ws: Workspace): string | null {
  const target = sshTarget(repo, ws);
  return target ? `vscode://vscode-remote/ssh-remote+${target}${workspaceFolder}` : null;
}

// sshConfig is a ~/.ssh/config block for one workspace of repo (#1516 B2),
// for repo names that do not fit the alias.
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
