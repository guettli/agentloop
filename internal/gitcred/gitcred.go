// Package gitcred makes a per-issue clone push-capable without ever writing the
// forge token to disk.
//
// Install configures the clone's local git to use agentloop itself as a
// credential helper; Run implements the git credential-helper protocol and
// resolves the token at push time from the same source as forge
// (internal/auth). Only an invocation of "agentloop git-credential" is stored
// in .git/config — never the literal token — so rotating the token needs no
// rewrite of any clone.
package gitcred

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/guettli/agentloop/internal/auth"
	"github.com/guettli/agentloop/internal/runstore"
)

// Install configures dir's local git so credential.helper is helperCmd. It is
// idempotent: git replaces the single local value.
//
// helperCmd must be of the shell-callback form "!<absolute-path> …" (optionally
// with the path single-quoted): a bare name would be resolved by git through
// $PATH at push time and silently break when the resolving directory drifts
// (issue #603 — the /data/bin PVC dir replaced the `auth` symlink and every
// authenticated git op aborted). Rejecting it here makes the invariant a
// contract instead of a hope.
func Install(ctx context.Context, dir, helperCmd string) error {
	if err := ValidateHelper(helperCmd); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "config", "--local", "credential.helper", helperCmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git config credential.helper: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ValidateHelper reports whether helperCmd is safe to install as a git
// credential.helper: a "!" shell-callback whose first token is an absolute
// path (bare names are $PATH-resolved and drift silently). Returns nil on OK.
func ValidateHelper(helperCmd string) error {
	rest, ok := strings.CutPrefix(helperCmd, "!")
	if !ok {
		return fmt.Errorf("credential helper %q must start with %q (shell-callback form)", helperCmd, "!")
	}
	rest = strings.TrimLeft(rest, " \t")
	// Accept both "!/abs/path …" and "!'/abs/path' …" — the second form is
	// what helperCmd() writes so a path with spaces still parses.
	path := rest
	if q, ok := strings.CutPrefix(rest, "'"); ok {
		end := strings.IndexByte(q, '\'')
		if end < 0 {
			return fmt.Errorf("credential helper %q: unterminated single-quoted path", helperCmd)
		}
		path = q[:end]
	} else if i := strings.IndexAny(rest, " \t"); i >= 0 {
		path = rest[:i]
	}
	if path == "" {
		return fmt.Errorf("credential helper %q: no binary path after %q", helperCmd, "!")
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("credential helper %q: binary path %q must be absolute (a bare name is $PATH-resolved and drifts silently)", helperCmd, path)
	}
	return nil
}

// EnsureGlobalHelper repairs the *global* git credential configuration for a
// forge host so every git invocation authenticates via agentloop's own
// credential helper — including ones that never pass through clone.CredArgs,
// such as an ambient `git fetch` on the shared clone cache or a git command the
// agent runs itself inside the worker. Without this a stale or hand-installed
// global helper (e.g. one that shells out to a binary no longer on PATH) makes
// those invocations fail with "could not read Username" on a private forge.
//
// It rewrites credential.https://<host>.helper to the two values git needs: an
// empty reset (dropping any previously-configured helper for this host) followed
// by helperCmd. Idempotent — repeated calls converge on the same two lines. A
// blank host or helperCmd is a no-op.
func EnsureGlobalHelper(ctx context.Context, host, helperCmd string) error {
	if host == "" || helperCmd == "" {
		return nil
	}
	if err := ValidateHelper(helperCmd); err != nil {
		return err
	}
	key := "credential.https://" + host + ".helper"
	// Drop any existing helpers for this host. `git config --unset-all` exits 5
	// when the key is absent, which is not an error for our purposes.
	if out, err := exec.CommandContext(ctx, "git", "config", "--global", "--unset-all", key).CombinedOutput(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 5 {
			return fmt.Errorf("git config --global --unset-all %s: %w\n%s", key, err, strings.TrimSpace(string(out)))
		}
	}
	// Empty reset first (drops any inherited helper git would otherwise run and
	// abort on), then agentloop's helper.
	for _, val := range []string{"", helperCmd} {
		if out, err := exec.CommandContext(ctx, "git", "config", "--global", "--add", key, val).CombinedOutput(); err != nil {
			return fmt.Errorf("git config --global --add %s: %w\n%s", key, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// Run implements the git credential-helper protocol for the given operation
// (get/store/erase). It reads key=value lines from in until a blank line. For
// "get" it resolves the token for the requested host and, if found, writes
// username/password to out. With no token it writes nothing and returns nil, so
// git fails the push fast instead of prompting (the worker Pod is non-interactive).
// store/erase are no-ops (the token is not cached).
//
// On a worker whose forge token comes from the leader
// (runstore.ForgeTokenFromLeader, #1623) github.com gets a fresh per-repo
// token from the leader and every other host none; env tokens are not used.
func Run(op string, in io.Reader, out io.Writer) error {
	if runstore.ForgeTokenFromLeader() {
		return RunWith(op, in, out, leaderTokenFor)
	}
	return RunWith(op, in, out, func(host string) (string, error) { return auth.TokenForDomain(host), nil })
}

// LeaderForgeHost is the only host the leader mints tokens for (a GitHub App).
const LeaderForgeHost = "github.com"

func leaderTokenFor(host string) (string, error) {
	if !strings.EqualFold(host, LeaderForgeHost) {
		return "", nil
	}
	return runstore.FetchForgeToken(context.Background())
}

// RunWith is Run with the token lookup supplied by the caller. A lookup
// error fails the helper, so git reports it instead of trying without
// credentials. An empty token writes nothing (git then fails the push fast).
func RunWith(op string, in io.Reader, out io.Writer, tokenFor func(host string) (string, error)) error {
	fields, err := parseRequest(in)
	if err != nil {
		return err
	}
	if op != "get" {
		return nil
	}
	host := fields["host"]
	if host == "" {
		return nil
	}
	token, err := tokenFor(host)
	if err != nil {
		return err
	}
	if token == "" {
		return nil
	}
	_, err = fmt.Fprintf(out, "username=%s\npassword=%s\n", UsernameForHost(host), token)
	return err
}

func parseRequest(in io.Reader) (map[string]string, error) {
	fields := map[string]string{}
	sc := bufio.NewScanner(in)
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			break // blank line terminates the request
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			fields[k] = v
		}
	}
	return fields, sc.Err()
}

// UsernameForHost returns the username git basic-auth expects for a token push
// on the given host. The token is the password; for Gitea/Forgejo the username
// is irrelevant, so x-access-token is a safe default.
func UsernameForHost(host string) string {
	switch host {
	case "gitlab.com":
		return "oauth2"
	case "bitbucket.org":
		return "x-token-auth"
	default:
		// github.com, GitHub Enterprise, Gitea, Forgejo, Codeberg, ...
		return "x-access-token"
	}
}
