// Package devclient holds the developer-machine commands of agentloop
// (#1516 B4): `login` (device login for an ssh-scoped token and the SSH key)
// and `ssh-proxy` (the OpenSSH ProxyCommand into IDE workspaces). The full
// agentloop binary and the small agentloop client the daemon offers for
// download (cmd/agentloop-client) both register them.
package devclient

// EnvServer and EnvToken are the environment variables the agentloop CLI
// reads for the daemon's URL and an API token.
const (
	EnvServer = "AGENTLOOP_SERVER"
	EnvToken  = "AGENTLOOP_TOKEN"
)
