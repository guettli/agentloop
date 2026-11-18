package devclient

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestRunSSHProxy(t *testing.T) {
	var gotPath, gotAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.EscapedPath(), r.Header.Get("Authorization")
		if strings.Contains(r.URL.Path, "/refused/") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"only the workspace's owner can connect to it"}`))
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		conn := websocket.NetConn(r.Context(), c, websocket.MessageBinary)
		defer func() { _ = conn.Close() }()
		_, _ = io.Copy(conn, conn)
	}))
	t.Cleanup(ts.Close)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv(EnvToken, "tok-123")
	t.Setenv(EnvServer, ts.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- runSSHProxy(ctx, inR, outW, "my repo", "ws-1", sshProxyOptions{server: ts.URL + "/"}) }()
	if _, err := inW.Write([]byte("SSH-2.0-client\r\n")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	if _, err := io.ReadFull(outR, buf); err != nil || string(buf) != "SSH-2.0-client\r\n" {
		t.Fatalf("echo = %q, %v", buf, err)
	}
	// ssh exits: stdin ends, the proxy closes the tunnel and returns cleanly.
	_ = inW.Close()
	go func() { _, _ = io.Copy(io.Discard, outR) }()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/v1/repos/my%20repo/workspaces/ws-1/ssh" || gotAuth != "Bearer tok-123" {
		t.Errorf("request %s, auth %q", gotPath, gotAuth)
	}

	err := runSSHProxy(ctx, strings.NewReader(""), io.Discard, "acme", "refused", sshProxyOptions{server: ts.URL})
	if err == nil || !strings.Contains(err.Error(), "(403): only the workspace's owner") {
		t.Errorf("refused: %v", err)
	}
	if err := runSSHProxy(ctx, nil, nil, "a", "b", sshProxyOptions{server: "ftp://x"}); err == nil {
		t.Error("ftp server accepted")
	}
}

func TestTokenName(t *testing.T) {
	for in, want := range map[string]string{
		"https://Agentloop.Example.com":      "agentloop.example.com",
		"https://agentloop.example.com/":     "agentloop.example.com",
		"https://agentloop.example.com:443/": "agentloop.example.com",
		"https://al.example.com:8443/x/y":    "al.example.com_8443",
		"http://localhost:8080":              "localhost_8080",
		"http://localhost:80":                "localhost",
		"http://[::1]:8080":                  "__1_8080",
	} {
		if got, err := tokenName(in); got != want || err != nil {
			t.Errorf("%s: %q %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "ftp://x", "agentloop.example.com"} {
		if got, err := tokenName(bad); err == nil {
			t.Errorf("%q accepted as %q", bad, got)
		}
	}
}

// A token is only ever sent to the server it belongs to (#1546).
func TestSSHProxyToken(t *testing.T) {
	const a, b = "https://a.example.com", "https://b.example.com:8443"
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", home)
	t.Setenv(EnvToken, "")
	t.Setenv(EnvServer, "")
	if _, err := sshProxyToken(a, ""); err == nil || !strings.Contains(err.Error(), "agentloop login --server "+a) {
		t.Errorf("no token: %v", err)
	}
	// The legacy single file is not used: it may belong to another server.
	legacy := filepath.Join(home, ".config", "agentloop", "token")
	_ = os.MkdirAll(filepath.Dir(legacy), 0o700)
	_ = os.WriteFile(legacy, []byte("legacy"), 0o600)
	if tok, err := sshProxyToken(a, ""); err == nil || !strings.Contains(err.Error(), "no longer read") {
		t.Errorf("legacy file: %q %v", tok, err)
	}
	fa, _ := serverTokenFile(a)
	if err := writeTokenFile(fa, "token-a"); err != nil {
		t.Fatal(err)
	}
	if tok, err := sshProxyToken(a+"/", ""); tok != "token-a" || err != nil {
		t.Errorf("a: %q %v", tok, err)
	}
	if tok, err := sshProxyToken(b, ""); err == nil {
		t.Errorf("b got a's token: %q", tok)
	}
	// $AGENTLOOP_TOKEN only for the server $AGENTLOOP_SERVER names.
	t.Setenv(EnvToken, "env-token")
	t.Setenv(EnvServer, a)
	if tok, err := sshProxyToken(b, ""); tok == "env-token" || err == nil || !strings.Contains(err.Error(), "is ignored") {
		t.Errorf("env token for another server: %q %v", tok, err)
	}
	if tok, _ := sshProxyToken(a, ""); tok != "token-a" {
		t.Errorf("a's file must win over env: %q", tok)
	}
	t.Setenv(EnvServer, b)
	if tok, _ := sshProxyToken(b, ""); tok != "env-token" {
		t.Errorf("env for b: %q", tok)
	}
	explicit := filepath.Join(t.TempDir(), "t")
	_ = os.WriteFile(explicit, []byte("explicit"), 0o600)
	if tok, _ := sshProxyToken(a, explicit); tok != "explicit" {
		t.Errorf("--token-file: %q", tok)
	}
}

func TestParseSSHHostAlias(t *testing.T) {
	for _, tc := range []struct {
		alias, prefix, repo, ws string
	}{
		{"agentloop--acme--ws-acme-1a2b3c", "", "acme", "ws-acme-1a2b3c"},
		{"agentloop--MyRepo--ws-myrepo-0f0f0f", "agentloop", "MyRepo", "ws-myrepo-0f0f0f"},
		{"agentloop--a--b--ws-x-1", "", "a--b", "ws-x-1"},
		{"acme-prod--repo.x--ws-repo-x-1", "acme-prod", "repo.x", "ws-repo-x-1"},
	} {
		repo, ws, err := parseSSHHostAlias(tc.alias, tc.prefix)
		if err != nil || repo != tc.repo || ws != tc.ws {
			t.Errorf("%q: got %q %q %v", tc.alias, repo, ws, err)
		}
	}
	for _, bad := range []string{"", "agentloop", "agentloop--", "agentloop--acme", "agentloop----ws-1", "agentloop--acme--", "other--acme--ws-1", "agentloopx--acme--ws-1"} {
		if repo, ws, err := parseSSHHostAlias(bad, ""); err == nil {
			t.Errorf("%q accepted as %q %q", bad, repo, ws)
		}
	}
}

func TestSSHProxyCmdHostAlias(t *testing.T) {
	cmd := NewSSHProxyCmd()
	cmd.SetArgs([]string{"--server", "https://x.example", "--host-alias", "nope", "extra"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.Execute(); err == nil {
		t.Error("--host-alias with arguments accepted")
	}
	cmd = NewSSHProxyCmd()
	cmd.SetArgs([]string{"--server", "https://x.example", "--host-alias", "nope"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "is not agentloop--<repo>--<workspace>") {
		t.Errorf("bad alias: %v", err)
	}
}
