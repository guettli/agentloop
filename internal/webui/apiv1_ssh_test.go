package webui

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/guettli/agentloop/internal/k8s"
	"github.com/guettli/agentloop/internal/webui/apiv1"
	"github.com/guettli/agentloop/internal/webui/store"
)

func testPubKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp)))
}

func TestAPIv1SSHKeys(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	key := testPubKey(t)
	body, _ := json.Marshal(apiv1.SSHKeyCreate{Key: key + " alice@laptop\n"})

	w := authedAPIAs(t, s, "alice", http.MethodPost, "/api/v1/ssh-keys", string(body))
	if w.Code != http.StatusCreated {
		t.Fatalf("add: %d %s", w.Code, w.Body)
	}
	var added apiv1.SSHKey
	decode(t, w, &added)
	if added.AuthorizedKey != key+" alice@laptop" || !strings.HasPrefix(added.Fingerprint, "SHA256:") {
		t.Errorf("added = %+v", added)
	}
	if w = authedAPIAs(t, s, "alice", http.MethodPost, "/api/v1/ssh-keys", string(body)); w.Code != http.StatusConflict {
		t.Errorf("duplicate: %d", w.Code)
	}
	for _, bad := range []string{`{"key":"nope"}`, `{"key":"command=\"x\" ` + key + `"}`, `{}`} {
		if w = authedAPIAs(t, s, "alice", http.MethodPost, "/api/v1/ssh-keys", bad); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", bad, w.Code)
		}
	}

	var list []apiv1.SSHKey
	decode(t, authedAPIAs(t, s, "alice", http.MethodGet, "/api/v1/ssh-keys", ""), &list)
	if len(list) != 1 || list[0].Id != added.Id {
		t.Errorf("alice's list = %+v", list)
	}
	decode(t, authedAPIAs(t, s, "bob", http.MethodGet, "/api/v1/ssh-keys", ""), &list)
	if len(list) != 0 {
		t.Errorf("bob sees %+v", list)
	}
	if w = authedAPIAs(t, s, "bob", http.MethodDelete, "/api/v1/ssh-keys/"+added.Id, ""); w.Code != http.StatusNotFound {
		t.Errorf("bob deletes alice's key: %d", w.Code)
	}

	// A new workspace gets its owner's keys.
	fake := &fakeWorkspaces{}
	s.cfg.Workspaces = fake
	if w = authedAPIAs(t, s, "alice", http.MethodPost, "/api/v1/repos/demo/workspaces", `{}`); w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if len(fake.keys) != 1 || len(fake.keys[0]) != 1 || fake.keys[0][0] != key+" alice@laptop" {
		t.Errorf("workspace keys = %v", fake.keys)
	}

	if w = authedAPIAs(t, s, "alice", http.MethodDelete, "/api/v1/ssh-keys/"+added.Id, ""); w.Code != http.StatusNoContent {
		t.Errorf("delete: %d %s", w.Code, w.Body)
	}
	decode(t, authedAPIAs(t, s, "alice", http.MethodGet, "/api/v1/ssh-keys", ""), &list)
	if len(list) != 0 {
		t.Errorf("after delete: %+v", list)
	}
}

// echoSSHD stands in for a workspace's sshd: it echoes what it reads.
func echoSSHD(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	return ln.Addr().String()
}

func TestAPIv1WorkspaceSSHTunnel(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	fake := &fakeWorkspaces{
		target: &k8s.Workspace{Name: "ws-demo-111111", Owner: "alice", Ready: true},
		addr:   echoSSHD(t),
	}
	s.cfg.Workspaces = fake
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	token := func(user string, scopes ...string) string {
		_, raw, err := s.cfg.Store.NewToken(user, "t", scopes, s.now().Add(time.Hour), s.now())
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	wsURL := ts.URL + "/api/v1/repos/demo/workspaces/ws-demo-111111/ssh"
	dial := func(h http.Header) (*websocket.Conn, int) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: h})
		if resp != nil && resp.Body != nil {
			defer func() { _ = resp.Body.Close() }()
		}
		if err != nil {
			if resp == nil {
				t.Fatalf("dial: %v", err)
			}
			return nil, resp.StatusCode
		}
		return c, http.StatusSwitchingProtocols
	}
	bearer := func(tok string) http.Header { return http.Header{"Authorization": {"Bearer " + tok}} }

	if c, code := dial(bearer(token("alice", store.TokenScopeAct))); c == nil {
		t.Errorf("owner's act token: %d", code)
	} else {
		_ = c.CloseNow()
	}
	sshToken := token("alice", store.TokenScopeSSH)
	c, code := dial(bearer(sshToken))
	if c == nil {
		t.Fatalf("owner's ssh token: %d", code)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn := websocket.NetConn(ctx, c, websocket.MessageBinary)
	if _, err := conn.Write([]byte("SSH-2.0-test\r\n")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 14)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "SSH-2.0-test\r\n" {
		t.Fatalf("echo = %q, %v", buf, err)
	}
	_ = conn.Close()

	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	cookie := http.Header{"Cookie": {SessionCookie + "=" + sess.Token}}
	for name, tc := range map[string]struct {
		h    http.Header
		want int
	}{
		"no credentials":    {http.Header{}, http.StatusUnauthorized},
		"read token":        {bearer(token("alice", store.TokenScopeRead)), http.StatusForbidden},
		"browser cookie":    {cookie, http.StatusForbidden},
		"other user's act":  {bearer(token("bob", store.TokenScopeAct)), http.StatusForbidden},
		"config-only token": {bearer(token("alice", store.TokenScopeConfig)), http.StatusForbidden},
		"bob's ssh token":   {bearer(token("bob", store.TokenScopeSSH)), http.StatusForbidden},
	} {
		if c, code := dial(tc.h); c != nil || code != tc.want {
			t.Errorf("%s: %d, want %d", name, code, tc.want)
		}
	}

	// An ssh-only token authenticates on the tunnel and nowhere else: not
	// on reads, not on generated mutations, not on hand-registered routes
	// that only check for some principal.
	for _, tc := range []struct{ method, target, body string }{
		{http.MethodGet, "/api/v1/repos/demo/workspaces", ""},
		{http.MethodGet, "/api/v1/ssh-keys", ""},
		{http.MethodPost, "/api/v1/repos/demo/workspaces", `{}`},
		{http.MethodPost, "/api/v1/gemini-auth/key", `{"key":"x"}`},
		{http.MethodGet, "/api/v1/claude-auth", ""},
		{http.MethodGet, "/api/v1/repos/demo/workspaces/ws-demo-111111/ssh/x", ""},
	} {
		var r *http.Request
		if tc.body == "" {
			r = httptest.NewRequest(tc.method, tc.target, nil)
		} else {
			r = httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body))
			r.Header.Set("Content-Type", "application/json")
		}
		r.Header.Set("Authorization", "Bearer "+sshToken)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, r)
		if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusNotFound {
			t.Errorf("ssh-only token on %s %s: %d, want 401", tc.method, tc.target, rec.Code)
		}
		if rec.Code == http.StatusNotFound && tc.target != "/api/v1/repos/demo/workspaces/ws-demo-111111/ssh/x" {
			t.Errorf("%s %s: 404", tc.method, tc.target)
		}
	}
	// A plain GET (no upgrade) is answered without touching the cluster.
	r := httptest.NewRequest(http.MethodGet, "/api/v1/repos/demo/workspaces/ws-demo-111111/ssh", nil)
	r.Header.Set("Authorization", "Bearer "+sshToken)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, r)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "ssh-proxy") {
		t.Errorf("plain GET: %d %s", rec.Code, rec.Body)
	}

	alice := bearer(sshToken)
	fake.targetErr = k8s.ErrWorkspaceNotReady
	if _, code := dial(alice); code != http.StatusConflict {
		t.Errorf("not ready: %d", code)
	}
	fake.target, fake.targetErr = nil, k8s.ErrWorkspaceNotFound
	if _, code := dial(alice); code != http.StatusNotFound {
		t.Errorf("not found: %d", code)
	}
	fake.target = &k8s.Workspace{Name: "ws-demo-111111", Owner: "alice", Ready: true}
	fake.targetErr, fake.addr = nil, "127.0.0.1:1"
	if _, code := dial(alice); code != http.StatusBadGateway {
		t.Errorf("sshd unreachable: %d", code)
	}
}

// A client that stops answering pings (a laptop gone to sleep) loses its
// tunnel, so the workspace's idle timer is not held open forever (#1551).
func TestSSHTunnelEndsWithoutPongs(t *testing.T) {
	oldInterval, oldTimeout := tunnelPingInterval, tunnelPingTimeout
	tunnelPingInterval, tunnelPingTimeout = 30*time.Millisecond, 30*time.Millisecond
	t.Cleanup(func() { tunnelPingInterval, tunnelPingTimeout = oldInterval, oldTimeout })

	s, _ := newTestServerWithConfigDB(t)
	s.cfg.Workspaces = &fakeWorkspaces{
		target: &k8s.Workspace{Name: "ws-demo-111111", Owner: "alice", Ready: true},
		addr:   echoSSHD(t),
	}
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	_, tok, err := s.cfg.Store.NewToken("alice", "t", []string{store.TokenScopeSSH}, s.now().Add(time.Hour), s.now())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, ts.URL+"/api/v1/repos/demo/workspaces/ws-demo-111111/ssh",
		&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + tok}}})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()
	// Not reading means not answering pings. Wait until the daemon has
	// given up on the client and counted the tunnel closed.
	deadline := time.Now().Add(3 * time.Second)
	for {
		s.wsActivity.mu.Lock()
		open := s.wsActivity.open["demo/ws-demo-111111"]
		s.wsActivity.mu.Unlock()
		if open == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("tunnel still open after the client stopped answering pings")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
