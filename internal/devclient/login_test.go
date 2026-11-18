package devclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testPubKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl laptop"

func TestWriteTokenFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a", "token")
	for _, tok := range []string{"one", "two"} {
		if err := writeTokenFile(p, tok); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(p)
	fi, _ := os.Stat(p)
	if string(b) != "two\n" || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Errorf("token file %q %v", b, fi.Mode())
	}
}

func TestPrintable(t *testing.T) {
	if got := printable("ok\x1b]0;evil\x07 \u009b2J"); got != "ok]0;evil 2J" {
		t.Errorf("printable = %q", got)
	}
}

func TestRunLogin(t *testing.T) {
	orig := sshG
	t.Cleanup(func() { sshG = orig })
	sshG = func(context.Context, string) (string, error) { return "proxycommand none\n", nil }
	var polls atomic.Int32
	var gotStart map[string]string
	outcome := "approved"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/cli-login/start":
			gotStart = body
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"deviceCode":"dev-secret","userCode":"BCDF-GHJK","verificationUrl":"https://al.example/cli-login","expiresIn":600,"interval":2,"sshAliasPrefix":"al.example"}`))
		case "/api/v1/cli-login/poll":
			if body["deviceCode"] != "dev-secret" {
				t.Errorf("poll with %q", body["deviceCode"])
			}
			if polls.Add(1) < 3 {
				_, _ = w.Write([]byte(`{"status":"pending"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"` + outcome + `","token":"agl_tok","user":"alice","keyAdded":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	dir := t.TempDir()
	pub := filepath.Join(dir, "id.pub")
	if err := os.WriteFile(pub, []byte(testPubKey+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(dir, "cfg", "agentloop", "token")
	var out bytes.Buffer
	var slept []time.Duration
	err := runLogin(context.Background(), &out, ts.Client(), loginOptions{server: ts.URL + "/", tokenFile: tokenFile, sshKey: pub},
		func(d time.Duration) { slept = append(slept, d) })
	if err != nil {
		t.Fatal(err)
	}
	if gotStart["publicKey"] != testPubKey || gotStart["client"] == "" {
		t.Errorf("start body: %v", gotStart)
	}
	if len(slept) != 2 || slept[0] != 2*time.Second {
		t.Errorf("slept %v", slept)
	}
	b, err := os.ReadFile(tokenFile)
	if err != nil || string(b) != "agl_tok\n" {
		t.Fatalf("token file: %q %v", b, err)
	}
	if fi, _ := os.Stat(tokenFile); fi.Mode().Perm() != 0o600 {
		t.Errorf("token file mode %v", fi.Mode().Perm())
	}
	for _, want := range []string{"BCDF-GHJK", "https://al.example/cli-login", "Signed in as alice", "Host al.example--*", " ssh-proxy --server " + ts.URL + " --alias-prefix al.example --token-file " + tokenFile + " --host-alias %n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}

	outcome = "denied"
	polls.Store(5)
	if err := runLogin(context.Background(), &out, ts.Client(), loginOptions{server: ts.URL, tokenFile: tokenFile, noSSHKey: true}, func(time.Duration) {}); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Errorf("denied: %v", err)
	}
	if gotStart["publicKey"] != "" {
		t.Errorf("--no-ssh-key sent %q", gotStart["publicKey"])
	}

	for name, content := range map[string]string{
		"openssh private": "-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAA\n-----END OPENSSH PRIVATE KEY-----\n",
		"putty":           "PuTTY-User-Key-File-3: ssh-ed25519\nEncryption: none\nPrivate-Lines: 1\nAAAA\n",
	} {
		priv := filepath.Join(dir, "priv")
		_ = os.WriteFile(priv, []byte(content), 0o600)
		polls.Store(0)
		before := gotStart
		err := runLogin(context.Background(), &out, ts.Client(), loginOptions{server: ts.URL, tokenFile: tokenFile, sshKey: priv}, func(time.Duration) {})
		if err == nil || !strings.Contains(err.Error(), "not an OpenSSH public key") {
			t.Errorf("%s: %v", name, err)
		}
		if fmt.Sprint(gotStart) != fmt.Sprint(before) {
			t.Errorf("%s: login started anyway", name)
		}
	}
	for _, server := range []string{"ftp://x", "http://agentloop.example.com"} {
		if err := runLogin(context.Background(), &out, ts.Client(), loginOptions{server: server, tokenFile: tokenFile}, func(time.Duration) {}); err == nil {
			t.Errorf("%s accepted", server)
		}
	}
	// A hanging server: the client's timeout ends the login.
	release := make(chan struct{})
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	t.Cleanup(hang.Close)
	t.Cleanup(func() { close(release) }) // runs before hang.Close
	hc := hang.Client()
	hc.Timeout = 100 * time.Millisecond
	if err := runLogin(context.Background(), &out, hc, loginOptions{server: hang.URL, tokenFile: tokenFile, noSSHKey: true}, func(time.Duration) {}); err == nil {
		t.Error("hanging server: no error")
	}
}

func TestSelfCommand(t *testing.T) {
	c := selfCommand()
	if c == "agentloop" || !(filepath.IsAbs(strings.Trim(c, `"`))) {
		t.Errorf("selfCommand = %q, want an absolute path", c)
	}
	if b := sshWildcardBlock(`"/a b/agentloop"`, "https://x", "x", ""); !strings.Contains(b, "Host x--*\n") ||
		!strings.Contains(b, `ProxyCommand "/a b/agentloop" ssh-proxy --server https://x --alias-prefix x --host-alias %n`) {
		t.Errorf("block:\n%s", b)
	}
}

// A relative --token-file goes into the block as an absolute path, and an
// existing block for another server is reported.
func TestRunLoginRelativeTokenFileAndOtherBlock(t *testing.T) {
	orig := sshG
	t.Cleanup(func() { sshG = orig })
	sshG = func(context.Context, string) (string, error) {
		return "proxycommand agentloop ssh-proxy --server https://other.example --alias-prefix al.example --host-alias %n\n", nil
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/cli-login/start" {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"deviceCode":"d","userCode":"BCDF-GHJK","verificationUrl":"x","expiresIn":60,"interval":1,"sshAliasPrefix":"al.example"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"approved","token":"t","user":"alice"}`))
	}))
	t.Cleanup(ts.Close)
	dir := t.TempDir()
	t.Chdir(dir)
	var out bytes.Buffer
	if err := runLogin(context.Background(), &out, ts.Client(), loginOptions{server: ts.URL, tokenFile: "rel/token", noSSHKey: true}, func(time.Duration) {}); err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(dir, "rel", "token")
	if b, _ := os.ReadFile(abs); string(b) != "t\n" {
		t.Errorf("token file %q", b)
	}
	for _, want := range []string{"--token-file " + abs + " ", "Warning: ~/.ssh/config already sends al.example--", "https://other.example"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}
