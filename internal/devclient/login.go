package devclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/crypto/ssh"
)

// loginOptions are the `login` flags.
type loginOptions struct {
	server    string
	tokenFile string
	sshKey    string
	noSSHKey  bool
}

// NewLoginCmd implements `agentloop login` (#1516 B4): a device login. The
// CLI shows a code, the user types it on the daemon's /cli-login page and
// approves; the daemon mints a token with the ssh scope (and stores the
// local public key), which the CLI writes to the token file that
// `agentloop ssh-proxy` reads. Works over ssh too: nothing needs a local
// browser.
func NewLoginCmd() *cobra.Command {
	var opts loginOptions
	cmd := &cobra.Command{
		Use:   "login",
		Short: "Get an SSH token for IDE workspaces (approve in the Web UI)",
		Long: "Starts a login on the AgentLoop server and shows a code. Open the URL it\n" +
			"prints, sign in, type the code and approve. The CLI then stores a token\n" +
			"with the ssh scope in ~/.config/agentloop/tokens/<server> (used by\n" +
			"ssh-proxy), the server adds your SSH public key to your keys, and the CLI\n" +
			"prints the server's ~/.ssh/config block.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			hc := &http.Client{Timeout: 30 * time.Second}
			return runLogin(cmd.Context(), cmd.OutOrStdout(), hc, opts, time.Sleep)
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.server, "server", os.Getenv(EnvServer),
		"base URL of the daemon, e.g. https://agentloop.example.com; default: $"+EnvServer)
	f.StringVar(&opts.tokenFile, "token-file", "", "where to write the token; default ~/.config/agentloop/tokens/<server>")
	f.StringVar(&opts.sshKey, "ssh-key", "",
		"public key to add to your keys; default: the first of ~/.ssh/id_ed25519.pub, id_ecdsa.pub, id_rsa.pub")
	f.BoolVar(&opts.noSSHKey, "no-ssh-key", false, "do not send a public key")
	return cmd
}

// defaultPublicKey is the first usual public key file that exists, or "".
func defaultPublicKey() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	for _, name := range []string{"id_ed25519.pub", "id_ecdsa.pub", "id_rsa.pub"} {
		p := filepath.Join(home, ".ssh", name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

type loginStart struct {
	DeviceCode      string `json:"deviceCode"`
	UserCode        string `json:"userCode"`
	VerificationURL string `json:"verificationUrl"`
	ExpiresIn       int    `json:"expiresIn"`
	Interval        int    `json:"interval"`
	SSHAliasPrefix  string `json:"sshAliasPrefix"`
}

type loginPoll struct {
	Status     string `json:"status"`
	Token      string `json:"token"`
	User       string `json:"user"`
	KeyAdded   bool   `json:"keyAdded"`
	KeyProblem string `json:"keyProblem"`
}

func loginPost(ctx context.Context, hc *http.Client, u string, body, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &e) == nil && e.Error != "" {
			return fmt.Errorf("%s (%d)", e.Error, resp.StatusCode)
		}
		return fmt.Errorf("%s: %s", u, resp.Status)
	}
	return json.Unmarshal(data, out)
}

func runLogin(ctx context.Context, out io.Writer, hc *http.Client, opts loginOptions, sleep func(time.Duration)) error {
	if opts.server == "" {
		return fmt.Errorf("no server: pass --server or set $%s", EnvServer)
	}
	base, err := url.Parse(strings.TrimRight(opts.server, "/"))
	if err != nil || (base.Scheme != "https" && base.Scheme != "http") || base.Host == "" {
		return fmt.Errorf("--server must be an http(s) URL, got %q", opts.server)
	}
	// The token travels in the poll response: plain http only to this machine.
	if base.Scheme == "http" && !isLoopbackHost(base.Hostname()) {
		return fmt.Errorf("--server %s: use https; plain http is only allowed for localhost", opts.server)
	}
	tokenFile := opts.tokenFile
	if tokenFile != "" {
		// ssh starts the ProxyCommand in any directory: the block needs an
		// absolute path.
		if tokenFile, err = filepath.Abs(tokenFile); err != nil {
			return err
		}
	}
	if tokenFile == "" {
		if tokenFile, err = serverTokenFile(base.String()); err != nil {
			return fmt.Errorf("token file: pass --token-file (%w)", err)
		}
	}
	var publicKey string
	if !opts.noSSHKey {
		keyFile := opts.sshKey
		if keyFile == "" {
			keyFile = defaultPublicKey()
		}
		if keyFile != "" {
			if publicKey, err = readPublicKey(keyFile); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(out, "SSH key: %s\n", keyFile)
		}
	}
	client, _ := os.Hostname()
	if client == "" {
		client = "unknown"
	}
	if len(client) > 64 {
		client = client[:64]
	}

	var start loginStart
	if err := loginPost(ctx, hc, base.String()+"/api/v1/cli-login/start",
		map[string]string{"client": client, "publicKey": publicKey}, &start); err != nil {
		return fmt.Errorf("start login: %w", err)
	}
	_, _ = fmt.Fprintf(out, "\nOpen %s\nand enter the code: %s\n\nWaiting for approval…\n",
		printable(start.VerificationURL), printable(start.UserCode))

	interval := time.Duration(start.Interval) * time.Second
	if interval < time.Second {
		interval = 2 * time.Second
	}
	deadline := time.Now().Add(time.Duration(start.ExpiresIn)*time.Second + interval)
	var poll loginPoll
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := loginPost(ctx, hc, base.String()+"/api/v1/cli-login/poll",
			map[string]string{"deviceCode": start.DeviceCode}, &poll); err != nil {
			return fmt.Errorf("poll login: %w", err)
		}
		if poll.Status != "pending" {
			break
		}
		if time.Now().After(deadline) {
			return errors.New("login expired; run agentloop login again")
		}
		sleep(interval)
	}
	switch poll.Status {
	case "approved":
	case "denied":
		return errors.New("login denied in the Web UI")
	default:
		return errors.New("login expired; run agentloop login again")
	}
	if poll.Token == "" {
		return errors.New("server approved the login but sent no token")
	}
	if err := writeTokenFile(tokenFile, poll.Token); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "\nSigned in as %s. Token (ssh scope) written to %s.\n", printable(poll.User), tokenFile)
	switch {
	case poll.KeyAdded:
		_, _ = fmt.Fprintln(out, "Your SSH key was added; workspaces created from now on accept it.")
	case poll.KeyProblem != "":
		_, _ = fmt.Fprintf(out, "SSH key: %s.\n", printable(poll.KeyProblem))
	}
	prefix := start.SSHAliasPrefix
	if prefix == "" {
		// A daemon from before #1546, or one without a usable prefix.
		prefix = defaultSSHAliasPrefix
		_, _ = fmt.Fprintf(out, "\nThe server sent no ssh alias prefix; using %q.\n", prefix)
	} else if !validAliasPrefix(prefix) {
		return fmt.Errorf("server sent an invalid ssh alias prefix %q", printable(prefix))
	}
	blockTokenFile := ""
	if opts.tokenFile != "" {
		blockTokenFile = tokenFile
		if !tokenFileFitsBlock(tokenFile) {
			_, _ = fmt.Fprintf(out, "\nWarning: the token file path %s has a space, quote or %%; the block cannot name it, so add --token-file to its ProxyCommand by hand (quoted, %% doubled).\n", tokenFile)
		}
	}
	block := sshWildcardBlock(selfCommand(), base.String(), prefix, blockTokenFile)
	switch state, other := sshBlockState(ctx, prefix, base.String()); state {
	case sshBlockPresent:
		_, _ = fmt.Fprintf(out, "\n~/.ssh/config already has the block for %s--*.\n", prefix)
	case sshBlockOther:
		_, _ = fmt.Fprintf(out, "\nWarning: ~/.ssh/config already sends %s--… elsewhere:\n  ProxyCommand %s\n"+
			"ssh uses the first matching block: put the block below before it, or remove the old one.\n\n%s\n",
			prefix, printable(other), block)
	default:
		_, _ = fmt.Fprintf(out, "\nAdd this block to ~/.ssh/config:\n\n%s\n", block)
	}
	return nil
}

func isLoopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// readPublicKey reads an OpenSSH public key file and returns the key in
// authorized_keys form; anything else (a private key, a PuTTY file) is an
// error, so no secret leaves the machine.
func readPublicKey(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("read --ssh-key: %w", err)
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, 16<<10))
	if err != nil {
		return "", fmt.Errorf("read --ssh-key: %w", err)
	}
	key, comment, _, _, err := ssh.ParseAuthorizedKey(b)
	if err != nil {
		return "", fmt.Errorf("%s is not an OpenSSH public key (pass the .pub file): %w", path, err)
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	if comment = printable(comment); comment != "" {
		line += " " + comment
	}
	return line, nil
}

// printable drops control characters from text the server sent, so it
// cannot drive the terminal.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return -1
		}
		return r
	}, s)
}

// selfCommand is how the ProxyCommand names this binary: by its absolute
// path, since an IDE started from the desktop (VS Code from the macOS Dock)
// often lacks ~/.local/bin in its PATH. Quoted when the path has spaces; "%"
// is doubled for ssh_config's token expansion.
func selfCommand() string {
	exe, err := os.Executable()
	if err != nil || strings.ContainsAny(exe, "\"\n") {
		return "agentloop"
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	exe = strings.ReplaceAll(exe, "%", "%%")
	if strings.ContainsAny(exe, " \t") {
		return `"` + exe + `"`
	}
	return exe
}

// sshWildcardBlock is the ~/.ssh/config block for every workspace of server,
// the one the Web UI shows, with command naming the agentloop binary. The
// prefix is always explicit, so the block does not depend on ssh-proxy's
// default.
func sshWildcardBlock(command, server, prefix, tokenFile string) string {
	extra := ""
	if tokenFile != "" && tokenFileFitsBlock(tokenFile) {
		extra = " --token-file " + tokenFile
	}
	return "Host " + prefix + "--*\n" +
		"  ProxyCommand " + command + " ssh-proxy --server " + server + " --alias-prefix " + prefix + extra + " --host-alias %n\n" +
		"  StrictHostKeyChecking accept-new\n" +
		"  UserKnownHostsFile ~/.ssh/known_hosts_agentloop\n" +
		"  ServerAliveInterval 30\n"
}

func tokenFileFitsBlock(p string) bool { return !strings.ContainsAny(p, " \t\"'%") }

// writeTokenFile replaces the token file atomically, readable only by the
// user.
func writeTokenFile(path, token string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".token-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(token + "\n"); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
