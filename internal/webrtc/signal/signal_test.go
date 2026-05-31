package signal

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// brokerServer starts the broker on a test server and returns its ws base URL.
func brokerServer(t *testing.T, store ClaimStore) string {
	t.Helper()
	b, err := New(store)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle("/ws", b.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	u.Scheme = "ws"
	return u.String()
}

func dial(t *testing.T, base, role, id, token string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	q := url.Values{"role": {role}, "id": {id}}
	if token != "" {
		q.Set("token", token)
	}
	return websocket.DefaultDialer.Dial(base+"/ws?"+q.Encode(), nil)
}

func TestClaimRules(t *testing.T) {
	base := brokerServer(t, nil)

	agent, _, err := dial(t, base, RoleAgent, "s1", "secret")
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}
	defer func() { _ = agent.Close() }()

	if _, resp, err := dial(t, base, RoleAgent, "s1", "wrong"); err == nil {
		t.Fatal("wrong token should be rejected")
	} else if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong token status = %v", resp)
	}

	if _, resp, err := dial(t, base, RoleAgent, "s1", "secret"); err == nil {
		t.Fatal("second live agent should be rejected")
	} else if resp == nil || resp.StatusCode != http.StatusConflict {
		t.Fatalf("double-agent status = %v", resp)
	}
}

func TestReclaimAfterDisconnect(t *testing.T) {
	base := brokerServer(t, nil)
	agent, _, err := dial(t, base, RoleAgent, "s1", "secret")
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	_ = agent.Close()

	// The server clears the agent slot asynchronously after the read loop ends.
	deadline := time.Now().Add(2 * time.Second)
	for {
		c, _, err := dial(t, base, RoleAgent, "s1", "secret")
		if err == nil {
			_ = c.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("reclaim never succeeded: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestBadParams(t *testing.T) {
	base := brokerServer(t, nil)
	if _, resp, err := dial(t, base, "bogus", "s1", ""); err == nil {
		t.Fatal("bad role should be rejected")
	} else if resp == nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad role status = %v", resp)
	}
}

func TestRelayAgentPhone(t *testing.T) {
	base := brokerServer(t, nil)

	agent, _, err := dial(t, base, RoleAgent, "s1", "secret")
	if err != nil {
		t.Fatalf("agent: %v", err)
	}
	defer func() { _ = agent.Close() }()
	phone, _, err := dial(t, base, RolePhone, "s1", "")
	if err != nil {
		t.Fatalf("phone: %v", err)
	}
	defer func() { _ = phone.Close() }()

	// phone -> agent
	if err := phone.WriteMessage(websocket.TextMessage, []byte(`{"sdp":"offer"}`)); err != nil {
		t.Fatalf("phone write: %v", err)
	}
	_ = agent.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, msg, err := agent.ReadMessage()
	if err != nil || string(msg) != `{"sdp":"offer"}` {
		t.Fatalf("agent received %q, %v", msg, err)
	}

	// agent -> phone
	if err := agent.WriteMessage(websocket.TextMessage, []byte(`{"sdp":"answer"}`)); err != nil {
		t.Fatalf("agent write: %v", err)
	}
	_ = phone.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, msg, err = phone.ReadMessage()
	if err != nil || string(msg) != `{"sdp":"answer"}` {
		t.Fatalf("phone received %q, %v", msg, err)
	}
}

func TestFileStorePersistsClaims(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claims.json")
	store := NewFileStore(path)

	// Claim through a broker, then drop it.
	base := brokerServer(t, store)
	agent, _, err := dial(t, base, RoleAgent, "s1", "secret")
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	_ = agent.Close()

	// A fresh broker loading the same store must reject a wrong token for s1.
	base2 := brokerServer(t, NewFileStore(path))
	if _, resp, err := dial(t, base2, RoleAgent, "s1", "wrong"); err == nil {
		t.Fatal("persisted claim should reject wrong token after restart")
	} else if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %v", resp)
	}
}
