package devcontainersshd

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

// runLauncher runs feature/agentloop-sshd with a stub sshd that accepts
// (acceptSetEnv) or rejects a config with SetEnv under -t, and with -D prints
// the config it was given. It returns that config.
func runLauncher(t *testing.T, acceptSetEnv bool, env ...string) string {
	t.Helper()
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("needs ssh-keygen")
	}
	tmp := t.TempDir()
	launcher := filepath.Join(tmp, "agentloop-sshd")
	b, err := feature.ReadFile("feature/agentloop-sshd")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(launcher, b, 0o755); err != nil {
		t.Fatal(err)
	}
	stub := filepath.Join(tmp, "sshd")
	check := "exit 0"
	if !acceptSetEnv {
		check = `grep -q '^SetEnv' "$3" && exit 1; exit 0`
	}
	script := "#!/bin/sh\ncase \"$1\" in\n-t) " + check + " ;;\n-D) cat \"$4\" ;;\nesac\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(tmp, "home")
	cmd := exec.Command("/bin/sh", launcher)
	cmd.Env = append([]string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "AGENTLOOP_SSHD_BIN=" + stub}, env...)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("launcher: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(home, ".agentloop-sshd", "ssh_host_ed25519_key")); err != nil {
		t.Errorf("no host key: %v", err)
	}
	return string(out)
}

func TestLauncherConfig(t *testing.T) {
	cfg := runLauncher(t, true,
		"GOCACHE=/cache/go build",
		"CERT=line1\nLD_PRELOAD=/tmp/x.so",
		`QUOTED=a"b`,
		`BACKSLASH=a\b`,
		"PERCENT=%d $x #c 'q'",
	)
	home := ""
	for _, line := range strings.Split(cfg, "\n") {
		if f := strings.Fields(line); len(f) == 3 && f[0] == "AuthorizedKeysFile" {
			home = strings.TrimSuffix(f[1], "/.ssh/authorized_keys")
		}
	}
	if home == "" || !strings.HasSuffix(home, "/home") {
		t.Errorf("AuthorizedKeysFile is not under the launcher's HOME:\n%s", cfg)
	}
	for _, want := range []string{"Port 2222", "PasswordAuthentication no", "Subsystem sftp internal-sftp", `"GOCACHE=/cache/go build"`, `"PERCENT=%d $x #c 'q'"`, `"HOME=` + home + `"`} {
		if !strings.Contains(cfg, want) {
			t.Errorf("config lacks %s:\n%s", want, cfg)
		}
	}
	// A multi-line value must not smuggle a variable in; values sshd_config
	// cannot quote are left out.
	for _, bad := range []string{"LD_PRELOAD", "CERT=", "QUOTED", "BACKSLASH", "AGENTLOOP_SSHD_BIN"} {
		if strings.Contains(cfg, bad) {
			t.Errorf("config contains %s:\n%s", bad, cfg)
		}
	}
}

func TestLauncherAuthorizedKeysAndUserBanner(t *testing.T) {
	keys := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIA a@x\nssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIB b@y"
	cfg := runLauncher(t, true, "AGENTLOOP_SSHD_AUTHORIZED_KEYS="+keys)
	var file string
	for _, line := range strings.Split(cfg, "\n") {
		if f := strings.Fields(line); len(f) == 3 && f[0] == "AuthorizedKeysFile" {
			file = f[2]
		}
	}
	if file == "" {
		t.Fatalf("no second AuthorizedKeysFile:\n%s", cfg)
	}
	got, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != keys+"\n" {
		t.Errorf("authorized keys = %q", got)
	}
	if fi, _ := os.Stat(file); fi.Mode().Perm() != 0o600 {
		t.Errorf("authorized keys mode %v", fi.Mode())
	}
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cfg, "\nVersionAddendum agentloop-user="+u.Username+"\n") {
		t.Errorf("no user banner for %s:\n%s", u.Username, cfg)
	}
	if strings.Contains(cfg, "AAAAC3") {
		t.Errorf("keys leaked into the config:\n%s", cfg)
	}
}

// TestLauncherBannerRecordedUser: the user agentloop-sshd-prepare recorded
// wins when it is a name with the running uid, and is ignored otherwise.
func TestLauncherBannerRecordedUser(t *testing.T) {
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "agentloop-user")
	for recorded, want := range map[string]string{
		u.Username:  u.Username,
		"root":      u.Username,
		"nosuchusr": u.Username,
		u.Uid:       u.Username,
		"":          u.Username,
	} {
		if u.Uid == "0" && recorded == "root" {
			continue
		}
		if err := os.WriteFile(file, []byte(recorded+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := runLauncher(t, true, "AGENTLOOP_SSHD_USER_FILE="+file)
		if !strings.Contains(cfg, "agentloop-user="+want+"\n") {
			t.Errorf("recorded %q: want %s in\n%s", recorded, want, cfg)
		}
	}
}
