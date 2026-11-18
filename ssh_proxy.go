package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/coder/websocket"
	"github.com/spf13/cobra"
)

// sshProxyOptions are the `ssh-proxy` flags.
type sshProxyOptions struct {
	server      string
	tokenFile   string
	hostAlias   string
	aliasPrefix string
}

// defaultSSHAliasPrefix starts the host aliases of `ssh-proxy --host-alias`:
// agentloop--<repo>--<workspace>.
const defaultSSHAliasPrefix = "agentloop"

// newSSHProxyCmd implements `agentloop ssh-proxy <repo> <workspace>`, an
// OpenSSH ProxyCommand that reaches an IDE workspace's sshd through the
// daemon's WebSocket tunnel (#1516 B2):
//
//	Host ws-acme-1a2b3c
//	  User vscode
//	  ProxyCommand agentloop ssh-proxy --server https://agentloop.example.com acme ws-acme-1a2b3c
//
// With --host-alias one wildcard block covers every workspace of a daemon
// (#1516 B4); ssh passes the alias as typed (%n), and the proxy reads repo
// and workspace from it:
//
//	Host agentloop--*
//	  ProxyCommand agentloop ssh-proxy --server https://agentloop.example.com --host-alias %n
//
//	ssh vscode@agentloop--acme--ws-acme-1a2b3c
//
// The token is read at run time, not shown as a flag default, so it stays
// out of `--help` and process listings.
func newSSHProxyCmd() *cobra.Command {
	var opts sshProxyOptions
	cmd := &cobra.Command{
		Use:   "ssh-proxy (<repo> <workspace> | --host-alias <prefix>--<repo>--<workspace>)",
		Short: "Connect stdin/stdout to an IDE workspace's sshd (ssh ProxyCommand)",
		Long: "Opens the daemon's SSH tunnel to a workspace and relays stdin and stdout,\n" +
			"for use as an OpenSSH ProxyCommand. The Web UI's Workspaces tab shows the\n" +
			"matching ~/.ssh/config block.\n\n" +
			"With --host-alias %n, one `Host agentloop--*` block serves every workspace:\n" +
			"the alias agentloop--<repo>--<workspace> names the target.\n\n" +
			"Needs an API token of the workspace's owner with the `ssh` scope, from\n" +
			"$" + envRepoToken + " or the token file (default ~/.config/agentloop/token).",
		Args: func(cmd *cobra.Command, args []string) error {
			if opts.hostAlias != "" {
				return cobra.NoArgs(cmd, args)
			}
			return cobra.ExactArgs(2)(cmd, args)
		},
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.hostAlias != "" {
				repo, ws, err := parseSSHHostAlias(opts.hostAlias, opts.aliasPrefix)
				if err != nil {
					return err
				}
				args = []string{repo, ws}
			}
			return runSSHProxy(cmd.Context(), os.Stdin, os.Stdout, args[0], args[1], opts)
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.server, "server", os.Getenv(envRepoServer),
		"base URL of the daemon, e.g. https://agentloop.example.com; default: $"+envRepoServer)
	f.StringVar(&opts.tokenFile, "token-file", "",
		"file holding the API token; default: $"+envRepoToken+", else ~/.config/agentloop/token")
	f.StringVar(&opts.hostAlias, "host-alias", "",
		"ssh host alias <prefix>--<repo>--<workspace> naming the target (pass %n), instead of the two arguments")
	f.StringVar(&opts.aliasPrefix, "alias-prefix", defaultSSHAliasPrefix,
		"prefix of --host-alias; give each daemon its own when you use several")
	return cmd
}

// parseSSHHostAlias splits <prefix>--<repo>--<workspace>. Workspace names
// are DNS labels whose dash runs are collapsed, so they never contain "--";
// the repo is everything between the prefix and the last "--".
func parseSSHHostAlias(alias, prefix string) (repo, workspace string, err error) {
	if prefix == "" {
		prefix = defaultSSHAliasPrefix
	}
	rest, ok := strings.CutPrefix(alias, prefix+"--")
	i := strings.LastIndex(rest, "--")
	if !ok || i <= 0 || i+2 == len(rest) {
		return "", "", fmt.Errorf("host alias %q is not %s--<repo>--<workspace>", alias, prefix)
	}
	return rest[:i], rest[i+2:], nil
}

// sshProxyToken finds the API token: --token-file, then $AGENTLOOP_TOKEN,
// then ~/.config/agentloop/token. ssh started by an IDE often lacks the
// shell's environment, hence the file.
func sshProxyToken(tokenFile string) (string, error) {
	if tokenFile == "" {
		if t := strings.TrimSpace(os.Getenv(envRepoToken)); t != "" {
			return t, nil
		}
		f, err := defaultTokenFile()
		if err != nil {
			return "", fmt.Errorf("no token: set $%s or pass --token-file", envRepoToken)
		}
		tokenFile = f
	}
	b, err := os.ReadFile(tokenFile)
	if err != nil {
		return "", fmt.Errorf("no token: set $%s or write it to %s (%w)", envRepoToken, tokenFile, err)
	}
	t := strings.TrimSpace(string(b))
	if t == "" {
		return "", fmt.Errorf("token file %s is empty", tokenFile)
	}
	return t, nil
}

// defaultTokenFile is ~/.config/agentloop/token, on every OS
// (os.UserConfigDir would be ~/Library/... on macOS), so the path the Web UI
// shows works everywhere. `agentloop login` writes it.
func defaultTokenFile() (string, error) {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "agentloop", "token"), nil
}

func sshTunnelURL(server, repo, workspace string) (string, error) {
	u, err := url.Parse(strings.TrimRight(server, "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", fmt.Errorf("--server must be an http(s) URL, got %q", server)
	}
	return u.String() + "/api/v1/repos/" + url.PathEscape(repo) + "/workspaces/" + url.PathEscape(workspace) + "/ssh", nil
}

func runSSHProxy(ctx context.Context, in io.Reader, out io.Writer, repo, workspace string, opts sshProxyOptions) error {
	if opts.server == "" {
		return fmt.Errorf("no server: pass --server or set $%s", envRepoServer)
	}
	target, err := sshTunnelURL(opts.server, repo, workspace)
	if err != nil {
		return err
	}
	token, err := sshProxyToken(opts.tokenFile)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, target, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}},
	})
	if resp != nil && resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err != nil {
		return sshProxyDialError(resp, err)
	}
	conn := websocket.NetConn(ctx, c, websocket.MessageBinary)
	defer func() { _ = conn.Close() }()
	var inputDone atomic.Bool
	go func() {
		// ssh closed its end: end the tunnel, which ends the copy below.
		_, _ = io.Copy(conn, in)
		inputDone.Store(true)
		_ = conn.Close()
	}()
	_, err = io.Copy(out, conn)
	if err != nil && !inputDone.Load() && !errors.Is(err, io.EOF) && ctx.Err() == nil && websocket.CloseStatus(err) == -1 {
		return fmt.Errorf("ssh tunnel: %w", err)
	}
	return nil
}

// sshProxyDialError turns a refused upgrade into the daemon's message.
func sshProxyDialError(resp *http.Response, err error) error {
	if resp == nil {
		return fmt.Errorf("ssh tunnel: %w", err)
	}
	msg := resp.Status
	if resp.Body != nil {
		var body struct {
			Error string `json:"error"`
		}
		if b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096)); json.Unmarshal(b, &body) == nil && body.Error != "" {
			msg = body.Error
		}
	}
	return fmt.Errorf("ssh tunnel refused (%d): %s", resp.StatusCode, msg)
}
