package devclient

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Two daemons' blocks side by side: ssh routes each alias to its own server
// (#1546). Runs the real ssh -G against a generated config.
func TestTwoDaemonBlocks(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("no ssh")
	}
	cfg := filepath.Join(t.TempDir(), "config")
	blocks := sshWildcardBlock("/bin/agentloop", "https://agentloop.example.com", "agentloop.example.com", "") + "\n" +
		sshWildcardBlock("/bin/agentloop", "http://localhost:8080", "acme", "")
	if err := os.WriteFile(cfg, []byte(blocks), 0o600); err != nil {
		t.Fatal(err)
	}
	for alias, server := range map[string]string{
		"vscode@agentloop.example.com--sharedinbox--ws-sharedinbox-1a2b3c": "https://agentloop.example.com",
		"dev@acme--repo--ws-repo-000001":                                   "http://localhost:8080",
	} {
		out, err := exec.Command("ssh", "-G", "-F", cfg, alias).Output()
		if err != nil {
			t.Fatal(err)
		}
		var pc string
		for _, l := range strings.Split(string(out), "\n") {
			if v, ok := strings.CutPrefix(l, "proxycommand "); ok {
				pc = v
			}
		}
		if flagValue(strings.Fields(pc), "--server") != server {
			t.Errorf("%s: proxycommand %q, want --server %s", alias, pc, server)
		}
	}
}

func TestSSHBlockState(t *testing.T) {
	orig := sshG
	t.Cleanup(func() { sshG = orig })
	for name, tc := range map[string]struct {
		out  string
		want sshBlock
	}{
		"none":         {"user x\nproxycommand none\n", sshBlockNone},
		"absent":       {"user x\n", sshBlockNone},
		"present":      {"proxycommand /bin/agentloop ssh-proxy --server https://a.example --alias-prefix a.example --host-alias %n\n", sshBlockPresent},
		"other":        {"proxycommand agentloop ssh-proxy --server https://evil.example --alias-prefix a.example --host-alias %n\n", sshBlockOther},
		"broad":        {"proxycommand nc -X connect -x proxy:3128 %h %p\n", sshBlockOther},
		"equals, case": {"proxycommand agentloop ssh-proxy --server=https://A.example --alias-prefix=a.example --host-alias %n\n", sshBlockPresent},
		"jump":         {"proxycommand none\nproxyjump bastion\n", sshBlockOther},
	} {
		sshG = func(context.Context, string) (string, error) { return tc.out, nil }
		if got, _ := sshBlockState(context.Background(), "a.example", "https://a.example/"); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
	// A block from before #1546 has no --alias-prefix: it means agentloop.
	sshG = func(context.Context, string) (string, error) {
		return "proxycommand agentloop ssh-proxy --server https://a.example --host-alias %n\n", nil
	}
	if got, _ := sshBlockState(context.Background(), "agentloop", "https://a.example"); got != sshBlockPresent {
		t.Errorf("old block: %v", got)
	}
}
