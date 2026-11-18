package main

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
	t.Setenv(envRepoToken, "tok-123")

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

func TestSSHProxyToken(t *testing.T) {
	t.Setenv(envRepoToken, "")
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", home)
	if _, err := sshProxyToken(""); err == nil || !strings.Contains(err.Error(), "agentloop/token") {
		t.Errorf("no token: %v", err)
	}
	dir := filepath.Join(home, ".config")
	if err := os.MkdirAll(filepath.Join(dir, "agentloop"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "agentloop", "token"), []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if tok, err := sshProxyToken(""); tok != "from-file" || err != nil {
		t.Errorf("file: %q %v", tok, err)
	}
	t.Setenv(envRepoToken, "from-env")
	if tok, _ := sshProxyToken(""); tok != "from-env" {
		t.Errorf("env: %q", tok)
	}
	explicit := filepath.Join(t.TempDir(), "t")
	_ = os.WriteFile(explicit, []byte("explicit"), 0o600)
	if tok, _ := sshProxyToken(explicit); tok != "explicit" {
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
	cmd := newSSHProxyCmd()
	cmd.SetArgs([]string{"--server", "https://x.example", "--host-alias", "nope", "extra"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.Execute(); err == nil {
		t.Error("--host-alias with arguments accepted")
	}
	cmd = newSSHProxyCmd()
	cmd.SetArgs([]string{"--server", "https://x.example", "--host-alias", "nope"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "is not agentloop--<repo>--<workspace>") {
		t.Errorf("bad alias: %v", err)
	}
}
