package devclient

import (
	"bufio"
	"context"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

var aliasPrefixRe = regexp.MustCompile(`^[a-z0-9.-]+$`)

// validAliasPrefix mirrors the daemon's rule (internal/webui/sshprefix.go):
// lowercase host characters, no "--", no leading or trailing '-'.
func validAliasPrefix(p string) bool {
	return aliasPrefixRe.MatchString(p) && !strings.Contains(p, "--") &&
		!strings.HasPrefix(p, "-") && !strings.HasSuffix(p, "-")
}

type sshBlock int

const (
	sshBlockNone    sshBlock = iota // no ProxyCommand for the alias yet (or no ssh)
	sshBlockPresent                 // a block for this server and prefix
	sshBlockOther                   // the alias already goes somewhere else
)

// sshG runs `ssh -G host` and returns its output; a variable for tests.
var sshG = func(ctx context.Context, host string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ssh", "-G", host).Output()
	return string(out), err
}

// sshBlockState asks ssh how it would reach a probe alias of prefix: not at
// all yet, through this server's block, or through some other ProxyCommand
// (an older block for another server, or a broad pattern) that would catch
// the new aliases first. It returns that other ProxyCommand.
func sshBlockState(ctx context.Context, prefix, server string) (sshBlock, string) {
	out, err := sshG(ctx, prefix+"--probe--ws-probe-000000")
	if err != nil {
		return sshBlockNone, ""
	}
	var proxyCommand, proxyJump string
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		key, val, _ := strings.Cut(sc.Text(), " ")
		switch key {
		case "proxycommand":
			proxyCommand = val
		case "proxyjump":
			proxyJump = val
		}
	}
	// ssh lets ProxyJump win over a later ProxyCommand.
	if proxyJump != "" && proxyJump != "none" {
		return sshBlockOther, "ProxyJump " + proxyJump
	}
	if proxyCommand == "" || proxyCommand == "none" {
		return sshBlockNone, ""
	}
	f := strings.Fields(proxyCommand)
	want, _ := tokenName(server)
	got, _ := tokenName(flagValue(f, "--server"))
	gotPrefix := flagValue(f, "--alias-prefix")
	if gotPrefix == "" {
		gotPrefix = defaultSSHAliasPrefix // a block from before #1546
	}
	if want != "" && got == want && gotPrefix == prefix {
		return sshBlockPresent, ""
	}
	return sshBlockOther, proxyCommand
}

// flagValue finds --flag value or --flag=value in a split command line.
func flagValue(f []string, flag string) string {
	for i, a := range f {
		if a == flag && i+1 < len(f) {
			return f[i+1]
		}
		if v, ok := strings.CutPrefix(a, flag+"="); ok {
			return v
		}
	}
	return ""
}
