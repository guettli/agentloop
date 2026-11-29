package webui

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/webui/store"
)

const testCLIPubKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl laptop"

func cliLoginDo(t *testing.T, s *Server, path string, body any, h http.Header) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range h {
		req.Header[k] = v
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestCLILoginFlow(t *testing.T) {
	s, _ := newTestServer(t)
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	sess, err := s.cfg.Store.NewSession("alice", time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	cookie := http.Header{"Cookie": {SessionCookie + "=" + sess.Token}}

	code, start := cliLoginDo(t, s, "/api/v1/cli-login/start", map[string]string{"client": "laptop", "publicKey": testCLIPubKey}, nil)
	if code != http.StatusCreated {
		t.Fatalf("start: %d %v", code, start)
	}
	device, user := start["deviceCode"].(string), start["userCode"].(string)
	if len(device) < 40 || len(user) != 9 || !strings.HasSuffix(start["verificationUrl"].(string), "/cli-login") || start["sshAliasPrefix"] == "" {
		t.Fatalf("start: %v", start)
	}

	if _, p := cliLoginDo(t, s, "/api/v1/cli-login/poll", map[string]string{"deviceCode": device}, nil); p["status"] != "pending" {
		t.Fatalf("poll before approval: %v", p)
	}
	if _, p := cliLoginDo(t, s, "/api/v1/cli-login/poll", map[string]string{"deviceCode": "wrong"}, nil); p["status"] != "expired" {
		t.Fatalf("poll with a wrong device code: %v", p)
	}

	// Only a browser session may look up or approve: no cookie, or any
	// bearer token, is refused.
	tok := func(scope string) http.Header {
		_, plain, err := s.cfg.Store.NewToken("alice", "t-"+scope, []string{scope}, time.Time{}, now)
		if err != nil {
			t.Fatal(err)
		}
		return http.Header{"Authorization": {"Bearer " + plain}}
	}
	for name, h := range map[string]http.Header{"none": nil, "act token": tok(store.TokenScopeAct), "ssh token": tok(store.TokenScopeSSH)} {
		for _, p := range []string{"/api/v1/cli-login/lookup", "/api/v1/cli-login/decide"} {
			if c, _ := cliLoginDo(t, s, p, map[string]any{"userCode": user, "approve": true}, h); c != http.StatusUnauthorized {
				t.Errorf("%s on %s: %d", name, p, c)
			}
		}
	}

	// The code as typed: lowercase, no dash.
	typed := strings.ToLower(strings.ReplaceAll(user, "-", ""))
	c, d := cliLoginDo(t, s, "/api/v1/cli-login/lookup", map[string]string{"userCode": typed}, cookie)
	if c != http.StatusOK || d["client"] != "laptop" || !strings.HasPrefix(d["keyFingerprint"].(string), "SHA256:") {
		t.Fatalf("lookup: %d %v", c, d)
	}
	if c, _ := cliLoginDo(t, s, "/api/v1/cli-login/lookup", map[string]string{"userCode": "BCDF-BCDF"}, cookie); c != http.StatusNotFound {
		t.Errorf("unknown code: %d", c)
	}

	c, dec := cliLoginDo(t, s, "/api/v1/cli-login/decide", map[string]any{"userCode": typed, "approve": true}, cookie)
	if c != http.StatusOK || dec["status"] != "approved" || dec["keyAdded"] != true {
		t.Fatalf("decide: %d %v", c, dec)
	}
	if c, _ := cliLoginDo(t, s, "/api/v1/cli-login/decide", map[string]any{"userCode": typed, "approve": true}, cookie); c != http.StatusNotFound {
		t.Errorf("second approval: %d", c)
	}

	_, p := cliLoginDo(t, s, "/api/v1/cli-login/poll", map[string]string{"deviceCode": device}, nil)
	plain, _ := p["token"].(string)
	if p["status"] != "approved" || p["user"] != "alice" || plain == "" || p["keyAdded"] != true {
		t.Fatalf("poll after approval: %v", p)
	}
	got, ok, err := s.cfg.Store.LookupToken(plain, now)
	if err != nil || !ok || got.Username != "alice" || !store.SSHOnly(got.Scopes) || got.ExpiresAt.IsZero() {
		t.Fatalf("minted token: %+v %v %v", got, ok, err)
	}
	keys, err := s.cfg.Store.ListSSHKeys("alice")
	if err != nil || len(keys) != 1 {
		t.Fatalf("keys: %v %v", keys, err)
	}
	// The token is handed out once.
	if _, p := cliLoginDo(t, s, "/api/v1/cli-login/poll", map[string]string{"deviceCode": device}, nil); p["status"] != "expired" || p["token"] != nil {
		t.Errorf("second poll: %v", p)
	}
}

func TestCLILoginDenyAndExpire(t *testing.T) {
	s, _ := newTestServer(t)
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	sess, _ := s.cfg.Store.NewSession("alice", 24*time.Hour, now)
	cookie := http.Header{"Cookie": {SessionCookie + "=" + sess.Token}}

	_, a := cliLoginDo(t, s, "/api/v1/cli-login/start", map[string]string{"client": "a"}, nil)
	if c, dec := cliLoginDo(t, s, "/api/v1/cli-login/decide", map[string]any{"userCode": a["userCode"], "approve": false}, cookie); c != http.StatusOK || dec["status"] != "denied" {
		t.Fatalf("deny: %d %v", c, dec)
	}
	if _, p := cliLoginDo(t, s, "/api/v1/cli-login/poll", map[string]string{"deviceCode": a["deviceCode"].(string)}, nil); p["status"] != "denied" || p["token"] != nil {
		t.Errorf("poll after deny: %v", p)
	}

	_, b := cliLoginDo(t, s, "/api/v1/cli-login/start", map[string]string{"client": "b"}, nil)
	now = now.Add(cliLoginTTL + time.Second)
	if c, _ := cliLoginDo(t, s, "/api/v1/cli-login/decide", map[string]any{"userCode": b["userCode"], "approve": true}, cookie); c != http.StatusNotFound {
		t.Errorf("approve after expiry: %d", c)
	}
	if _, p := cliLoginDo(t, s, "/api/v1/cli-login/poll", map[string]string{"deviceCode": b["deviceCode"].(string)}, nil); p["status"] != "expired" {
		t.Errorf("poll after expiry: %v", p)
	}
	toks, _ := s.cfg.Store.ListTokens()
	if len(toks) != 0 {
		t.Errorf("tokens minted without approval: %d", len(toks))
	}
}

func TestCLILoginStartValidation(t *testing.T) {
	s, _ := newTestServer(t)
	for name, body := range map[string]map[string]string{
		"no client":    {},
		"long client":  {"client": strings.Repeat("x", 65)},
		"control char": {"client": "a\nb"},
		"bad key":      {"client": "a", "publicKey": "not a key"},
		"private key":  {"client": "a", "publicKey": "-----BEGIN OPENSSH PRIVATE KEY-----"},
	} {
		if c, _ := cliLoginDo(t, s, "/api/v1/cli-login/start", body, nil); c != http.StatusBadRequest {
			t.Errorf("%s: %d", name, c)
		}
	}
	for i := range cliLoginMaxPerSource {
		if c, _ := cliLoginDo(t, s, "/api/v1/cli-login/start", map[string]string{"client": "x"}, nil); c != http.StatusCreated {
			t.Fatalf("start %d: %d", i, c)
		}
	}
	if c, _ := cliLoginDo(t, s, "/api/v1/cli-login/start", map[string]string{"client": "x"}, nil); c != http.StatusTooManyRequests {
		t.Errorf("over the per-source cap: %d", c)
	}
	// Other sources still get in, up to the global cap.
	for i := cliLoginMaxPerSource; i < cliLoginMaxPending; i++ {
		h := http.Header{"X-Forwarded-For": {"198.51.100.7, 10.0.0." + strconv.Itoa(i)}}
		if c, _ := cliLoginDo(t, s, "/api/v1/cli-login/start", map[string]string{"client": "x"}, h); c != http.StatusCreated {
			t.Fatalf("start %d: %d", i, c)
		}
	}
	h := http.Header{"X-Forwarded-For": {"10.9.9.9"}}
	if c, _ := cliLoginDo(t, s, "/api/v1/cli-login/start", map[string]string{"client": "x"}, h); c != http.StatusTooManyRequests {
		t.Errorf("over the global cap: %d", c)
	}
}

func TestCLILoginCSRF(t *testing.T) {
	s, _ := newTestServer(t)
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	sess, _ := s.cfg.Store.NewSession("alice", time.Hour, now)
	_, start := cliLoginDo(t, s, "/api/v1/cli-login/start", map[string]string{"client": "a"}, nil)
	body := `{"userCode":"` + start["userCode"].(string) + `","approve":true}`
	for name, tc := range map[string]struct {
		ct, site string
		want     int
	}{
		"text/plain form":  {"text/plain", "", http.StatusUnsupportedMediaType},
		"urlencoded form":  {"application/x-www-form-urlencoded", "", http.StatusUnsupportedMediaType},
		"same-site page":   {"application/json", "same-site", http.StatusForbidden},
		"cross-site fetch": {"application/json", "cross-site", http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/cli-login/decide", strings.NewReader(body))
		req.Header.Set("Content-Type", tc.ct)
		if tc.site != "" {
			req.Header.Set("Sec-Fetch-Site", tc.site)
		}
		req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s: %d, want %d", name, rec.Code, tc.want)
		}
	}
	if toks, _ := s.cfg.Store.ListTokens(); len(toks) != 0 {
		t.Fatalf("a refused request minted %d tokens", len(toks))
	}
	// The SPA's own request: same-origin JSON.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/cli-login/decide", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("same-origin: %d %s", rec.Code, rec.Body)
	}
}

func TestCLILoginRevokesUncollectedToken(t *testing.T) {
	s, _ := newTestServer(t)
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	sess, _ := s.cfg.Store.NewSession("alice", 24*time.Hour, now)
	cookie := http.Header{"Cookie": {SessionCookie + "=" + sess.Token}}
	_, a := cliLoginDo(t, s, "/api/v1/cli-login/start", map[string]string{"client": "a"}, nil)
	if c, _ := cliLoginDo(t, s, "/api/v1/cli-login/decide", map[string]any{"userCode": a["userCode"], "approve": true}, cookie); c != http.StatusOK {
		t.Fatalf("decide: %d", c)
	}
	if toks, _ := s.cfg.Store.ListTokens(); len(toks) != 1 {
		t.Fatalf("tokens after approval: %d", len(toks))
	}
	// The CLI never polls; the next start after the grace period cleans up.
	now = now.Add(cliLoginTTL + time.Minute)
	if c, _ := cliLoginDo(t, s, "/api/v1/cli-login/start", map[string]string{"client": "b"}, nil); c != http.StatusCreated {
		t.Fatalf("start: %d", c)
	}
	if toks, _ := s.cfg.Store.ListTokens(); len(toks) != 0 {
		t.Errorf("uncollected token kept: %d", len(toks))
	}
	if _, p := cliLoginDo(t, s, "/api/v1/cli-login/poll", map[string]string{"deviceCode": a["deviceCode"].(string)}, nil); p["status"] != "expired" || p["token"] != nil {
		t.Errorf("late poll: %v", p)
	}
}
