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
	"fmt"
	"io"
	"os/exec"
	"strings"

	"github.com/guettli/agentloop/internal/auth"
)

// Install configures dir's local git so credential.helper is helperCmd. It is
// idempotent: git replaces the single local value.
func Install(ctx context.Context, dir, helperCmd string) error {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "config", "--local", "credential.helper", helperCmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git config credential.helper: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Run implements the git credential-helper protocol for the given operation
// (get/store/erase). It reads key=value lines from in until a blank line. For
// "get" it resolves the token for the requested host and, if found, writes
// username/password to out. With no token it writes nothing and returns nil, so
// git fails the push fast instead of prompting (the worker Pod is non-interactive).
// store/erase are no-ops (the token is not cached).
func Run(op string, in io.Reader, out io.Writer) error {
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
	token := auth.TokenForDomain(host)
	if token == "" {
		return nil
	}
	_, err = fmt.Fprintf(out, "username=%s\npassword=%s\n", usernameForHost(host), token)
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

// usernameForHost returns the username git basic-auth expects for a token push
// on the given host. The token is the password; for Gitea/Forgejo the username
// is irrelevant, so x-access-token is a safe default.
func usernameForHost(host string) string {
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
