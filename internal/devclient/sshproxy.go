package devclient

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
	"time"

	"github.com/coder/websocket"
	"github.com/spf13/cobra"
)

// sshProxyOptions are the `ssh-proxy` flags.
type sshProxyOptions struct {
	server      string
	tokenFile   string
	hostAlias   string
	aliasPrefix string
	// startWait is how long to wait for a starting (or paused, which the
	// daemon then resumes) workspace; 0 means defaultStartWait.
	startWait time.Duration
	// retryEvery is the pause between attempts; 0 means 3 s.
	retryEvery time.Duration
	// progress gets "workspace is starting" notes (ssh shows stderr).
	progress io.Writer
}

// defaultStartWait covers a resume: the new Pod is usually up in seconds,
// but its image may have to be pulled on the node first.
const defaultStartWait = 3 * time.Minute

// defaultSSHAliasPrefix starts the host aliases of `ssh-proxy --host-alias`:
// agentloop--<repo>--<workspace>.
const defaultSSHAliasPrefix = "agentloop"

// NewSSHProxyCmd implements `agentloop ssh-proxy <repo> <workspace>`, an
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
func NewSSHProxyCmd() *cobra.Command {
	var opts sshProxyOptions
	cmd := &cobra.Command{
		Use:   "ssh-proxy (<repo> <workspace> | --host-alias <prefix>--<repo>--<workspace>)",
		Short: "Connect stdin/stdout to an IDE workspace's sshd (ssh ProxyCommand)",
		Long: "Opens the daemon's SSH tunnel to a workspace and relays stdin and stdout,\n" +
			"for use as an OpenSSH ProxyCommand. The Web UI's Workspaces tab shows the\n" +
			"matching ~/.ssh/config block.\n\n" +
			"With --host-alias %n, one `Host <prefix>--*` block per server serves every\n" +
			"workspace: the alias <prefix>--<repo>--<workspace> names the target.\n\n" +
			"Needs an API token of the workspace's owner with the `ssh` scope: --token-file,\n" +
			"else ~/.config/agentloop/tokens/<server> (written by agentloop login), else\n" +
			"$" + EnvToken + " when $" + EnvServer + " is the same server.",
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
			opts.progress = cmd.ErrOrStderr()
			return runSSHProxy(cmd.Context(), os.Stdin, os.Stdout, args[0], args[1], opts)
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.server, "server", os.Getenv(EnvServer),
		"base URL of the daemon, e.g. https://agentloop.example.com; default: $"+EnvServer)
	f.StringVar(&opts.tokenFile, "token-file", "",
		"file holding the API token; default: ~/.config/agentloop/tokens/<server>")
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

// sshProxyToken finds the API token for server (#1546), never one that
// belongs to another server: --token-file, then the server's own file
// ~/.config/agentloop/tokens/<server> (`agentloop login` writes it), then
// $AGENTLOOP_TOKEN only when $AGENTLOOP_SERVER names the same server. ssh
// started by an IDE often lacks the shell's environment, hence the file.
func sshProxyToken(server, tokenFile string) (string, error) {
	if tokenFile != "" {
		return readTokenFile(tokenFile)
	}
	f, err := serverTokenFile(server)
	if err != nil {
		return "", err
	}
	if _, statErr := os.Stat(f); statErr == nil {
		return readTokenFile(f)
	}
	var notes []string
	if t := strings.TrimSpace(os.Getenv(EnvToken)); t != "" {
		if envName, err := tokenName(os.Getenv(EnvServer)); err == nil {
			if name, _ := tokenName(server); name == envName {
				return t, nil
			}
		}
		notes = append(notes, fmt.Sprintf("$%s is ignored: it is used only when $%s names this server", EnvToken, EnvServer))
	}
	if legacy := filepath.Join(filepath.Dir(filepath.Dir(f)), "token"); fileExists(legacy) {
		notes = append(notes, legacy+" is no longer read (a token per server now)")
	}
	msg := fmt.Sprintf("no token for %s: run agentloop login --server %s (or pass --token-file)", server, server)
	if len(notes) > 0 {
		msg += "; " + strings.Join(notes, "; ")
	}
	return "", errors.New(msg)
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func readTokenFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read token: %w", err)
	}
	t := strings.TrimSpace(string(b))
	if t == "" {
		return "", fmt.Errorf("token file %s is empty", path)
	}
	return t, nil
}

// tokenName is the file name of a server's token: the host, lowercase, with
// a non-default port as _<port>; path, trailing slash and IPv6 brackets do
// not matter, and nothing in it is illegal on Windows.
func tokenName(server string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(server))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
		return "", fmt.Errorf("--server must be an http(s) URL, got %q", server)
	}
	name := strings.ToLower(u.Hostname())
	if port := u.Port(); port != "" && port != defaultPort[u.Scheme] {
		name += "_" + port
	}
	return strings.ReplaceAll(name, ":", "_"), nil
}

// serverTokenFile is ~/.config/agentloop/tokens/<tokenName>, on every OS
// (os.UserConfigDir would be ~/Library/... on macOS), so the path is the
// same everywhere.
func serverTokenFile(server string) (string, error) {
	name, err := tokenName(server)
	if err != nil {
		return "", err
	}
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "agentloop", "tokens", name), nil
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
		return fmt.Errorf("no server: pass --server or set $%s", EnvServer)
	}
	target, err := sshTunnelURL(opts.server, repo, workspace)
	if err != nil {
		return err
	}
	token, err := sshProxyToken(opts.server, opts.tokenFile)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c, err := dialTunnel(ctx, target, token, opts)
	if err != nil {
		return err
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

// dialTunnel opens the tunnel. While the daemon answers 409 (the workspace
// is starting, or was paused and is being resumed, #1551) it retries for
// opts.startWait; once it has seen a 409 it also retries 502, the new Pod
// whose sshd is not listening yet.
func dialTunnel(ctx context.Context, target, token string, opts sshProxyOptions) (*websocket.Conn, error) {
	wait, every := opts.startWait, opts.retryEvery
	if wait == 0 {
		wait = defaultStartWait
	}
	if every == 0 {
		every = 3 * time.Second
	}
	progress := opts.progress
	if progress == nil {
		progress = io.Discard
	}
	deadline := time.Now().Add(wait)
	starting := false
	for {
		c, resp, err := websocket.Dial(ctx, target, &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}},
		})
		if err == nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			return c, nil
		}
		code, derr := sshProxyDialError(resp, err)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		retry := resp != nil && ((resp.StatusCode == http.StatusConflict && code == "workspace-starting") ||
			(starting && resp.StatusCode == http.StatusBadGateway))
		if !retry || time.Now().After(deadline) {
			return nil, derr
		}
		if !starting {
			_, _ = fmt.Fprintln(progress, "agentloop: workspace is starting, waiting…")
			starting = true
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(every):
		}
	}
}

// sshProxyDialError turns a refused upgrade into the daemon's message.
// It also returns the daemon's error code (workspace-starting, …).
func sshProxyDialError(resp *http.Response, err error) (string, error) {
	if resp == nil {
		return "", fmt.Errorf("ssh tunnel: %w", err)
	}
	msg, code := resp.Status, ""
	if resp.Body != nil {
		var body struct {
			Error string `json:"error"`
			Code  string `json:"code"`
		}
		if b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096)); json.Unmarshal(b, &body) == nil && body.Error != "" {
			msg, code = body.Error, body.Code
		}
	}
	return code, fmt.Errorf("ssh tunnel refused (%d): %s", resp.StatusCode, msg)
}

// defaultPort is the port a URL may omit, per scheme.
var defaultPort = map[string]string{"https": "443", "http": "80"}
