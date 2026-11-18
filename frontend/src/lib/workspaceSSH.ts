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

// sshUsableRepo: repo names that go into a ProxyCommand without quoting.
// Nothing quotes the same way for /bin/sh and Windows OpenSSH (which runs
// the command without a shell), so other names get no SSH instructions.
export function sshUsableRepo(repo: string): boolean {
  return /^[A-Za-z0-9._-]+$/.test(repo);
}

// sshAlias is the workspace's host alias, or null when the repo name does not
// fit the wildcard block: VS Code lowercases the host of a vscode-remote URI,
// and repo names are case-sensitive, so only lowercase names get an alias.
// The per-workspace block below covers the rest.
export function sshAlias(repo: string, ws: Workspace): string | null {
  if (!/^[a-z0-9._-]+$/.test(repo) || !/^[a-z0-9-]+$/.test(ws.name) || ws.name.includes("--")) return null;
  return `${sshAliasPrefix}--${repo}--${ws.name}`;
}

// sshTarget is what `ssh` takes: <login>@<alias>.
export function sshTarget(repo: string, ws: Workspace): string | null {
  const alias = sshAlias(repo, ws);
  return alias && ws.sshUser ? `${ws.sshUser}@${alias}` : null;
}

// vscodeLink opens the workspace's checkout in VS Code through Remote-SSH,
// for a host that ~/.ssh/config resolves (the wildcard block or the
// per-workspace one); the link only names a host, it changes no
// configuration.
export function vscodeLink(target: string): string {
  return `vscode://vscode-remote/ssh-remote+${target}${workspaceFolder}`;
}

// sshConfig is a ~/.ssh/config block for one workspace of repo (#1516 B2),
// for repo names that do not fit the alias; only for sshUsableRepo names.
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
