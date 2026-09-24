package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newTestGeminiAuth returns a geminiAuth rooted at a temp HOME, with live
// validation pointed at the given stub base URL ("" disables validation).
func newTestGeminiAuth(t *testing.T, validateBaseURL string) (*geminiAuth, string) {
	t.Helper()
	home := t.TempDir()
	return &geminiAuth{
		home:            home,
		validateBaseURL: validateBaseURL,
		httpClient:      http.DefaultClient,
		now:             func() time.Time { return time.Unix(0, 0) },
	}, home
}

// stubModelsServer returns an httptest server whose /v1beta/models replies with
// the given status, so key validation can be exercised without the real API.
func stubModelsServer(t *testing.T, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1beta/models") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		// The key must arrive in the header, never the query string (so it
		// cannot leak into a url.Error or proxy log — see validateKey).
		if r.URL.Query().Get("key") != "" {
			t.Errorf("API key leaked into query string: %s", r.URL.RawQuery)
		}
		if r.Header.Get("x-goog-api-key") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

const goodKey = "AIzaSyTestKey000000000000000000000000000" // shape-valid stand-in

func TestGeminiEnvRoundTrip(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, ".gemini", ".env")

	// Absent file → empty.
	if v := readEnvVar(p, geminiKeyEnvVar); v != "" {
		t.Fatalf("readEnvVar on absent file = %q, want empty", v)
	}
	// Set, then read back.
	if err := writeEnvVar(p, geminiKeyEnvVar, goodKey); err != nil {
		t.Fatal(err)
	}
	if v := readEnvVar(p, geminiKeyEnvVar); v != goodKey {
		t.Fatalf("readEnvVar = %q, want %q", v, goodKey)
	}
	// File is 0600 (holds a secret).
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf(".env perm = %o, want 600", perm)
	}
}

func TestGeminiEnvPreservesOtherKeys(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, ".gemini", ".env")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	// A pre-existing unrelated var and a comment.
	if err := os.WriteFile(p, []byte("# my env\nGOOGLE_CLOUD_PROJECT=proj-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeEnvVar(p, geminiKeyEnvVar, goodKey); err != nil {
		t.Fatal(err)
	}
	if v := readEnvVar(p, "GOOGLE_CLOUD_PROJECT"); v != "proj-123" {
		t.Fatalf("unrelated var not preserved: %q", v)
	}
	if v := readEnvVar(p, geminiKeyEnvVar); v != goodKey {
		t.Fatalf("key not set: %q", v)
	}
	// Removing the key preserves the unrelated var (file not deleted).
	if err := writeEnvVar(p, geminiKeyEnvVar, ""); err != nil {
		t.Fatal(err)
	}
	if v := readEnvVar(p, "GOOGLE_CLOUD_PROJECT"); v != "proj-123" {
		t.Fatalf("unrelated var lost after key removal: %q", v)
	}
	if v := readEnvVar(p, geminiKeyEnvVar); v != "" {
		t.Fatalf("key not removed: %q", v)
	}
}

func TestGeminiEnvDeletedWhenEmpty(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, ".gemini", ".env")
	if err := writeEnvVar(p, geminiKeyEnvVar, goodKey); err != nil {
		t.Fatal(err)
	}
	if err := writeEnvVar(p, geminiKeyEnvVar, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("expected .env removed when it became empty, stat err = %v", err)
	}
}

func TestParseEnvLine(t *testing.T) {
	cases := []struct {
		in, k, v string
		ok       bool
	}{
		{"GEMINI_API_KEY=abc", "GEMINI_API_KEY", "abc", true},
		{"export GEMINI_API_KEY=abc", "GEMINI_API_KEY", "abc", true},
		{`FOO="quoted val"`, "FOO", "quoted val", true},
		{"FOO='single'", "FOO", "single", true},
		{"  # comment", "", "", false},
		{"", "", "", false},
		{"NOEQUALS", "", "", false},
	}
	for _, c := range cases {
		k, v, ok := parseEnvLine(c.in)
		if ok != c.ok || k != c.k || v != c.v {
			t.Errorf("parseEnvLine(%q) = (%q,%q,%v), want (%q,%q,%v)", c.in, k, v, ok, c.k, c.v, c.ok)
		}
	}
}

func TestValidateGeminiKeyShape(t *testing.T) {
	if err := validateGeminiKeyShape(goodKey); err != nil {
		t.Fatalf("good key rejected: %v", err)
	}
	for _, bad := range []string{"", "short", "has space in it 0000000000000000000", strings.Repeat("x", 300)} {
		if err := validateGeminiKeyShape(bad); err == nil {
			t.Errorf("expected shape error for %q", bad)
		}
	}
}

func TestGeminiSetKeyValidated(t *testing.T) {
	srv := stubModelsServer(t, http.StatusOK)
	g, home := newTestGeminiAuth(t, srv.URL)
	st, err := g.SetKey(context.Background(), goodKey)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Connected || !st.Validated {
		t.Fatalf("status = %+v, want connected+validated", st)
	}
	if st.KeyHint == "" || strings.Contains(st.KeyHint, goodKey[8:20]) {
		t.Fatalf("KeyHint %q should be masked", st.KeyHint)
	}
	if got := readEnvVar(filepath.Join(home, ".gemini", ".env"), geminiKeyEnvVar); got != goodKey {
		t.Fatalf("key not persisted: %q", got)
	}
}

func TestGeminiSetKeyRejectedNotSaved(t *testing.T) {
	srv := stubModelsServer(t, http.StatusBadRequest)
	g, home := newTestGeminiAuth(t, srv.URL)
	if _, err := g.SetKey(context.Background(), goodKey); err == nil {
		t.Fatal("expected rejection error")
	}
	if got := readEnvVar(filepath.Join(home, ".gemini", ".env"), geminiKeyEnvVar); got != "" {
		t.Fatalf("rejected key must not be saved, got %q", got)
	}
}

func TestGeminiSetKeyInconclusiveSavesUnverified(t *testing.T) {
	srv := stubModelsServer(t, http.StatusInternalServerError)
	g, _ := newTestGeminiAuth(t, srv.URL)
	st, err := g.SetKey(context.Background(), goodKey)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Connected || st.Validated {
		t.Fatalf("status = %+v, want connected but not validated", st)
	}
	if st.Detail == "" {
		t.Fatal("expected a Detail note explaining the unverified save")
	}
}

func TestGeminiSetKeyNoKeyLeakOnNetworkError(t *testing.T) {
	// A base URL that fails to connect drives the "inconclusive" path, whose
	// detail is returned to the client and logged. The key must never appear in
	// it (regression guard for the query-string leak).
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := srv.URL
	srv.Close() // now nothing is listening → dial error

	g, _ := newTestGeminiAuth(t, closedURL)
	st, err := g.SetKey(context.Background(), goodKey)
	if err != nil {
		t.Fatal(err)
	}
	if st.Validated {
		t.Fatal("expected unverified on a dial failure")
	}
	if strings.Contains(st.Detail, goodKey) {
		t.Fatalf("API key leaked into Detail: %q", st.Detail)
	}
}

func TestGeminiStatusAndDisconnect(t *testing.T) {
	g, home := newTestGeminiAuth(t, "") // no validation
	if st := g.Status(); st.Connected {
		t.Fatal("fresh home should be not connected")
	}
	if _, err := g.SetKey(context.Background(), goodKey); err != nil {
		t.Fatal(err)
	}
	if st := g.Status(); !st.Connected || st.KeyHint == "" {
		t.Fatalf("after set, status = %+v", st)
	}
	// OAuth token coexistence is reported.
	if err := os.WriteFile(filepath.Join(home, ".gemini", "oauth_creds.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := g.Status(); !st.OAuth {
		t.Fatal("expected OAuth=true when oauth_creds.json present")
	}
	if _, err := g.Disconnect(); err != nil {
		t.Fatal(err)
	}
	if st := g.Status(); st.Connected {
		t.Fatal("after disconnect, should not be connected")
	}
}

func TestGeminiAuthHTTPHandlers(t *testing.T) {
	srv := stubModelsServer(t, http.StatusOK)
	s, _ := newTestServer(t)
	g, _ := newTestGeminiAuth(t, srv.URL)
	s.geminiAuth = g

	// Status: not connected.
	w := authedAPI(t, s, "GET", "/api/v1/gemini-auth", "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET status code = %d", w.Code)
	}
	var st geminiAuthStatus
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Connected {
		t.Fatal("want not connected initially")
	}

	// Set key.
	w = authedAPI(t, s, "POST", "/api/v1/gemini-auth/key", `{"apiKey":"`+goodKey+`"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("POST key code = %d body=%s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.Connected || !st.Validated {
		t.Fatalf("after POST key, status = %+v", st)
	}

	// Empty key rejected with 400.
	w = authedAPI(t, s, "POST", "/api/v1/gemini-auth/key", `{"apiKey":""}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("empty key code = %d, want 400", w.Code)
	}

	// Disconnect.
	w = authedAPI(t, s, "POST", "/api/v1/gemini-auth/disconnect", "")
	if w.Code != http.StatusOK {
		t.Fatalf("disconnect code = %d", w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Connected {
		t.Fatal("want disconnected")
	}
}

// --- Connect with Google (OAuth) ---------------------------------------------

func stubTokenServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.FormValue("grant_type") != "authorization_code" || r.FormValue("code") == "" || r.FormValue("code_verifier") == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_request"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestGeminiOAuthStartURL(t *testing.T) {
	g, _ := newTestGeminiAuth(t, "")
	g.authEndpoint = "https://accounts.google.com/o/oauth2/v2/auth"
	raw, err := g.OAuthStart()
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	checks := map[string]string{
		"client_id":             geminiOAuthClientID,
		"redirect_uri":          geminiOAuthRedirectURI,
		"response_type":         "code",
		"code_challenge_method": "S256",
		"access_type":           "offline",
		"prompt":                "consent",
	}
	for k, want := range checks {
		if got := q.Get(k); got != want {
			t.Errorf("authorize URL %s = %q, want %q", k, got, want)
		}
	}
	if q.Get("code_challenge") == "" || q.Get("state") == "" {
		t.Fatalf("missing code_challenge/state: %v", q)
	}
	if !strings.Contains(q.Get("scope"), "cloud-platform") {
		t.Fatalf("scope missing cloud-platform: %q", q.Get("scope"))
	}
	if g.oauthSess == nil || g.oauthSess.state != q.Get("state") {
		t.Fatal("session state not stored / mismatched")
	}
}

func TestGeminiOAuthCompleteWritesCreds(t *testing.T) {
	g, home := newTestGeminiAuth(t, "")
	g.authEndpoint = "https://accounts.google.com/o/oauth2/v2/auth"
	g.tokenEndpoint = stubTokenServer(t, http.StatusOK,
		`{"access_token":"AT","refresh_token":"RT","expires_in":3599,"scope":"s","token_type":"Bearer","id_token":"ID"}`).URL

	if _, err := g.OAuthStart(); err != nil {
		t.Fatal(err)
	}
	state := g.oauthSess.state
	pasted := "http://localhost:8976/oauth2callback?code=abc123&state=" + url.QueryEscape(state)
	st, err := g.OAuthComplete(context.Background(), pasted)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Connected || !st.OAuth {
		t.Fatalf("status = %+v, want connected+oauth", st)
	}
	// oauth_creds.json written with the exchanged tokens.
	data, err := os.ReadFile(filepath.Join(home, ".gemini", "oauth_creds.json"))
	if err != nil {
		t.Fatal(err)
	}
	var creds geminiOAuthCreds
	if err := json.Unmarshal(data, &creds); err != nil {
		t.Fatal(err)
	}
	if creds.AccessToken != "AT" || creds.RefreshToken != "RT" || creds.TokenType != "Bearer" {
		t.Fatalf("creds = %+v", creds)
	}
	if creds.ExpiryDate <= 0 {
		t.Fatalf("expiry_date not set: %d", creds.ExpiryDate)
	}
	// settings.json selects oauth-personal.
	sdata, err := os.ReadFile(filepath.Join(home, ".gemini", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var s map[string]any
	if err := json.Unmarshal(sdata, &s); err != nil {
		t.Fatal(err)
	}
	got := s["security"].(map[string]any)["auth"].(map[string]any)["selectedType"]
	if got != "oauth-personal" {
		t.Fatalf("selectedType = %v, want oauth-personal", got)
	}
	// Session cleared after success.
	if g.oauthSess != nil {
		t.Fatal("oauth session not cleared after completion")
	}
}

func TestGeminiOAuthStateMismatch(t *testing.T) {
	g, home := newTestGeminiAuth(t, "")
	g.authEndpoint = "https://x"
	g.tokenEndpoint = stubTokenServer(t, http.StatusOK, `{"access_token":"AT","refresh_token":"RT"}`).URL
	if _, err := g.OAuthStart(); err != nil {
		t.Fatal(err)
	}
	_, err := g.OAuthComplete(context.Background(), "http://localhost:8976/oauth2callback?code=abc&state=WRONG")
	if err == nil || !strings.Contains(err.Error(), "state mismatch") {
		t.Fatalf("want state mismatch error, got %v", err)
	}
	if _, e := os.Stat(filepath.Join(home, ".gemini", "oauth_creds.json")); !os.IsNotExist(e) {
		t.Fatal("creds must not be written on state mismatch")
	}
}

func TestGeminiOAuthNoRefreshToken(t *testing.T) {
	g, home := newTestGeminiAuth(t, "")
	g.authEndpoint = "https://x"
	g.tokenEndpoint = stubTokenServer(t, http.StatusOK, `{"access_token":"AT","expires_in":3599}`).URL
	if _, err := g.OAuthStart(); err != nil {
		t.Fatal(err)
	}
	pasted := "http://localhost:8976/oauth2callback?code=abc&state=" + g.oauthSess.state
	_, err := g.OAuthComplete(context.Background(), pasted)
	if err == nil || !strings.Contains(err.Error(), "no refresh token") {
		t.Fatalf("want no-refresh-token error, got %v", err)
	}
	if _, e := os.Stat(filepath.Join(home, ".gemini", "oauth_creds.json")); !os.IsNotExist(e) {
		t.Fatal("creds must not be written without a refresh token")
	}
}

func TestParseOAuthRedirect(t *testing.T) {
	cases := []struct {
		in         string
		wantCode   string
		wantErrSub string
	}{
		{"http://localhost:8976/oauth2callback?code=C1&state=S1", "C1", ""},
		{"localhost:8976/oauth2callback?code=C2&state=S2", "C2", ""},
		{"code=C3&state=S3", "C3", ""},
		{"http://localhost:8976/?error=access_denied", "", "access_denied"},
		{"", "", "paste"},
		{"http://localhost:8976/?state=only", "", "no authorization code"},
	}
	for _, c := range cases {
		code, _, err := parseOAuthRedirect(c.in)
		if c.wantErrSub != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErrSub) {
				t.Errorf("parseOAuthRedirect(%q) err = %v, want contains %q", c.in, err, c.wantErrSub)
			}
			continue
		}
		if err != nil || code != c.wantCode {
			t.Errorf("parseOAuthRedirect(%q) = (%q,%v), want code %q", c.in, code, err, c.wantCode)
		}
	}
}

func TestGeminiOAuthHTTPHandlers(t *testing.T) {
	s, _ := newTestServer(t)
	g, home := newTestGeminiAuth(t, "")
	g.authEndpoint = "https://accounts.google.com/o/oauth2/v2/auth"
	g.tokenEndpoint = stubTokenServer(t, http.StatusOK,
		`{"access_token":"AT","refresh_token":"RT","expires_in":3599,"token_type":"Bearer"}`).URL
	s.geminiAuth = g

	// start → returns a URL
	w := authedAPI(t, s, "POST", "/api/v1/gemini-auth/oauth/start", "")
	if w.Code != http.StatusOK {
		t.Fatalf("oauth/start code = %d body=%s", w.Code, w.Body.String())
	}
	var startResp struct{ URL string }
	if err := json.Unmarshal(w.Body.Bytes(), &startResp); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(startResp.URL, "https://accounts.google.com/") {
		t.Fatalf("unexpected auth url %q", startResp.URL)
	}
	state := g.oauthSess.state

	// callback → completes, writes creds
	body := `{"redirectUrl":"http://localhost:8976/oauth2callback?code=abc&state=` + state + `"}`
	w = authedAPI(t, s, "POST", "/api/v1/gemini-auth/oauth/callback", body)
	if w.Code != http.StatusOK {
		t.Fatalf("oauth/callback code = %d body=%s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(home, ".gemini", "oauth_creds.json")); err != nil {
		t.Fatalf("creds not written: %v", err)
	}
}

// selectedTypeIn reads security.auth.selectedType from a settings.json path.
func selectedTypeIn(t *testing.T, path string) string {
	t.Helper()
	d, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var s map[string]any
	if err := json.Unmarshal(d, &s); err != nil {
		t.Fatalf("settings.json not JSON: %v", err)
	}
	sec, _ := s["security"].(map[string]any)
	auth, _ := sec["auth"].(map[string]any)
	v, _ := auth["selectedType"].(string)
	return v
}

// The key and OAuth paths must not shadow each other: SetKey pins
// gemini-api-key, an OAuth login pins oauth-personal, and Disconnect clears it.
func TestGeminiAuthTypeSelection(t *testing.T) {
	g, home := newTestGeminiAuth(t, "") // no live key validation
	sp := filepath.Join(home, ".gemini", "settings.json")

	if _, err := g.SetKey(context.Background(), goodKey); err != nil {
		t.Fatal(err)
	}
	if got := selectedTypeIn(t, sp); got != "gemini-api-key" {
		t.Fatalf("after SetKey selectedType=%q, want gemini-api-key", got)
	}
	// Simulate a subsequent Google sign-in.
	if err := g.writeSelectedAuthType("oauth-personal"); err != nil {
		t.Fatal(err)
	}
	// Saving a key again must re-pin the key path (the HIGH regression).
	if _, err := g.SetKey(context.Background(), goodKey); err != nil {
		t.Fatal(err)
	}
	if got := selectedTypeIn(t, sp); got != "gemini-api-key" {
		t.Fatalf("SetKey did not re-pin after oauth-personal: %q", got)
	}
	// Disconnect reverts to the default (no selectedType).
	if _, err := g.Disconnect(); err != nil {
		t.Fatal(err)
	}
	if got := selectedTypeIn(t, sp); got != "" {
		t.Fatalf("Disconnect left selectedType=%q, want cleared", got)
	}
}

// A settings.json we cannot round-trip (gemini-cli allows comments) must not be
// clobbered — writeSelectedAuthType refuses and leaves it untouched.
func TestGeminiSettingsRefusesNonJSON(t *testing.T) {
	g, home := newTestGeminiAuth(t, "")
	sp := filepath.Join(home, ".gemini", "settings.json")
	if err := os.MkdirAll(filepath.Dir(sp), 0o700); err != nil {
		t.Fatal(err)
	}
	original := "// operator settings\n{\n  \"ui\": {\"theme\": \"dark\"}\n}\n"
	if err := os.WriteFile(sp, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	err := g.writeSelectedAuthType("oauth-personal")
	if err == nil || !strings.Contains(err.Error(), "not plain JSON") {
		t.Fatalf("want refuse error, got %v", err)
	}
	got, _ := os.ReadFile(sp)
	if string(got) != original {
		t.Fatalf("settings.json was modified:\n%s", got)
	}
}
