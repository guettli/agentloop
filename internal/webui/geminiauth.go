package webui

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// geminiAuth backs the Web UI's "Reconnect Gemini" card. The gemini agent
// (acpx launches `gemini --acp`) can authenticate two ways, both persisted
// under $HOME/.gemini — which is part of runstore.CredentialEntries, so whatever
// is written here rides the fleet-global credential blob a PV-free worker pulls
// from the leader (issue #1089), no separate Kubernetes Secret:
//
//   - Connect with Google (recommended) — uses the operator's Gemini/AI Pro
//     subscription. gemini-cli's own OAuth is interactive and loopback-only, so
//     we run it ourselves with gemini's public client (see the geminiOAuth*
//     section) and write oauth_creds.json, which gemini-cli loads as cached
//     credentials and refreshes in place. The one manual step is pasting back
//     the loopback-redirected URL, because it lands on the operator's browser.
//   - API key — a Google AI Studio key stored as GEMINI_API_KEY in
//     $HOME/.gemini/.env (bills on the API tier, not the subscription).
//
// Either way the worker must run gemini with GEMINI_CLI_TRUST_WORKSPACE=true
// (set in the gemini tool's acpx-config env) so the CLI trusts the clone and
// loads ~/.gemini. Contrast claude, which reconnects by driving
// `claude auth login` under a pty (see claudeauth.go).

// geminiKeyEnvVar is the env var the Gemini CLI reads its AI Studio key from.
const geminiKeyEnvVar = "GEMINI_API_KEY"

// geminiValidateTimeout bounds the live key-validation call so a slow or
// unreachable API never hangs the save request.
const geminiValidateTimeout = 15 * time.Second

// defaultGeminiValidateBaseURL is the Generative Language API host whose
// models.list endpoint accepts an `?key=` and returns 200 for a valid key and
// 400 (API_KEY_INVALID) for a bad one — the cheapest authenticated probe.
const defaultGeminiValidateBaseURL = "https://generativelanguage.googleapis.com"

// geminiAuth manages the Gemini API key stored at $HOME/.gemini/.env.
type geminiAuth struct {
	// home is the resolved $HOME whose .gemini/.env holds the key. Read once at
	// construction so tests can point it at a temp dir.
	home string

	// validateBaseURL is the Generative Language API base used for live key
	// checks; overridable in tests. Empty means no live validation (save the
	// key as-is and report it unverified).
	validateBaseURL string
	httpClient      *http.Client

	// authEndpoint / tokenEndpoint are Google's OAuth endpoints, overridable in
	// tests. Used by the "Connect with Google" flow that authenticates the Pro
	// subscription (see geminiOAuth* below).
	authEndpoint  string
	tokenEndpoint string

	mu  sync.Mutex
	now func() time.Time

	oauthMu   sync.Mutex
	oauthSess *geminiOAuthSession
}

func newGeminiAuth() *geminiAuth {
	return &geminiAuth{
		home:            os.Getenv("HOME"),
		validateBaseURL: defaultGeminiValidateBaseURL,
		httpClient:      &http.Client{Timeout: geminiValidateTimeout},
		authEndpoint:    geminiOAuthAuthEndpoint,
		tokenEndpoint:   geminiOAuthTokenEndpoint,
		now:             time.Now,
	}
}

// geminiDir is $HOME/.gemini — the CLI's config dir, snapshotted to workers.
func (g *geminiAuth) geminiDir() string { return filepath.Join(g.home, ".gemini") }

// envPath is $HOME/.gemini/.env — the dotenv file the CLI loads for a trusted
// workspace, from which it reads GEMINI_API_KEY.
func (g *geminiAuth) envPath() string { return filepath.Join(g.geminiDir(), ".env") }

// oauthCredsPath is $HOME/.gemini/oauth_creds.json — present only if someone
// completed the interactive "Sign in with Google" flow. Read for status so the
// page can note a subscription login coexists, but the Web UI only manages the
// API key.
func (g *geminiAuth) oauthCredsPath() string {
	return filepath.Join(g.geminiDir(), "oauth_creds.json")
}

// geminiAuthStatus is the reconnect view of the Gemini credentials.
type geminiAuthStatus struct {
	// Connected is true when a GEMINI_API_KEY is stored in .gemini/.env.
	Connected bool `json:"connected"`
	// KeyHint is a masked form of the stored key (first 4 + last 4), so the
	// operator can recognize which key is set without exposing it.
	KeyHint string `json:"keyHint,omitempty"`
	// Validated is true when the most recent save confirmed the key live
	// against the API. Status alone never sets it (no key material is re-sent
	// to the API on a plain status read); it is populated by SetKey's result.
	Validated bool `json:"validated"`
	// Detail carries a short, human-readable note (e.g. "saved but could not
	// be verified: <reason>") for the SPA to surface.
	Detail string `json:"detail,omitempty"`
	// OAuth is true when a Sign-in-with-Google token (oauth_creds.json) also
	// exists — informational; the Web UI manages the API key, not the token.
	OAuth bool `json:"oauth"`
}

// maskKey returns a first4…last4 hint for a key, or "" for a short/empty key.
func maskKey(key string) string {
	if len(key) < 12 {
		return ""
	}
	return key[:4] + "…" + key[len(key)-4:]
}

// Status reports whether an API key is stored. It never fails and never
// contacts the API: a missing/unreadable file is simply "not connected".
func (g *geminiAuth) Status() geminiAuthStatus {
	st := geminiAuthStatus{}
	if key := readEnvVar(g.envPath(), geminiKeyEnvVar); key != "" {
		st.Connected = true
		st.KeyHint = maskKey(key)
	}
	if _, err := os.Stat(g.oauthCredsPath()); err == nil {
		st.OAuth = true
		st.Connected = true // a Sign-in-with-Google (subscription) login also counts
	}
	return st
}

// validateKeyError is a sentinel distinguishing "the API says this key is bad"
// (reject the save) from an inconclusive network failure (save but flag
// unverified).
var errKeyRejected = errors.New("gemini rejected the API key")

// SetKey validates the key's shape, optionally checks it live against the API,
// and persists it to .gemini/.env. A key the API explicitly rejects is not
// saved; a key that cannot be checked (network/timeout) is saved and reported
// unverified so an air-gapped leader is not blocked.
func (g *geminiAuth) SetKey(ctx context.Context, key string) (geminiAuthStatus, error) {
	if g.home == "" {
		return geminiAuthStatus{}, errors.New("HOME is not set; cannot locate the Gemini config directory")
	}
	key = strings.TrimSpace(key)
	if err := validateGeminiKeyShape(key); err != nil {
		return geminiAuthStatus{}, err
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	validated := false
	detail := ""
	if g.validateBaseURL != "" {
		if err := g.validateKey(ctx, key); err != nil {
			if errors.Is(err, errKeyRejected) {
				slog.Warn("gemini API rejected the pasted key; not saving", "component", "webui", "subsystem", "gemini-auth")
				return geminiAuthStatus{}, err
			}
			// Inconclusive (network/timeout): save anyway, flag unverified.
			detail = "saved, but could not verify the key against the API: " + err.Error()
			slog.Warn("could not verify the gemini key; saving unverified", "component", "webui", "subsystem", "gemini-auth", "detail", detail)
		} else {
			validated = true
		}
	}

	if err := writeEnvVar(g.envPath(), geminiKeyEnvVar, key); err != nil {
		return geminiAuthStatus{}, fmt.Errorf("write %s: %w", g.envPath(), err)
	}
	// Pin the auth type to the key path so a leftover oauth-personal from an
	// earlier Google sign-in can't make gemini ignore this key.
	if err := g.writeSelectedAuthType("gemini-api-key"); err != nil {
		return geminiAuthStatus{}, err
	}
	slog.Info("stored gemini API key", "component", "webui", "subsystem", "gemini-auth", "validated", validated, "key_hint", maskKey(key))

	st := g.Status()
	st.Validated = validated
	st.Detail = detail
	return st, nil
}

// Disconnect removes the stored GEMINI_API_KEY. Other lines in .env (if any)
// are preserved; the file is deleted if it becomes empty.
func (g *geminiAuth) Disconnect() (geminiAuthStatus, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := writeEnvVar(g.envPath(), geminiKeyEnvVar, ""); err != nil {
		return geminiAuthStatus{}, fmt.Errorf("clear %s: %w", g.envPath(), err)
	}
	// Also drop a Sign-in-with-Google token, so Disconnect fully disconnects
	// regardless of which method was used.
	if err := os.Remove(g.oauthCredsPath()); err != nil && !os.IsNotExist(err) {
		return geminiAuthStatus{}, fmt.Errorf("remove %s: %w", g.oauthCredsPath(), err)
	}
	// Clear the pinned auth type so a re-connect starts from gemini-cli's default
	// resolution rather than a stale selectedType.
	if err := g.writeSelectedAuthType(""); err != nil {
		return geminiAuthStatus{}, err
	}
	slog.Info("removed gemini credentials", "component", "webui", "subsystem", "gemini-auth")
	return g.Status(), nil
}

// validateKey does a models.list GET with the key. 2xx = valid; 400/403 =
// rejected (errKeyRejected); anything else (5xx, network, timeout) = an
// inconclusive error the caller treats as "save unverified".
func (g *geminiAuth) validateKey(ctx context.Context, key string) error {
	ctx, cancel := context.WithTimeout(ctx, geminiValidateTimeout)
	defer cancel()
	// The key goes in the x-goog-api-key header, NOT the query string: on a
	// network failure net/http returns a *url.Error whose message embeds the
	// full URL, and that error flows into logs and the client-facing detail. A
	// key in the query string would leak there (and into any proxy access log);
	// in a header it never appears in the URL or the error.
	url := strings.TrimRight(g.validateBaseURL, "/") + "/v1beta/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("x-goog-api-key", key)
	resp, err := g.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized:
		return fmt.Errorf("%w (HTTP %d)", errKeyRejected, resp.StatusCode)
	default:
		return fmt.Errorf("unexpected status HTTP %d", resp.StatusCode)
	}
}

// validateGeminiKeyShape rejects input that cannot be a valid AI Studio key,
// before it is stored or sent anywhere. It is deliberately lenient about the
// exact format (Google may change it) but catches empties, whitespace and
// pasted surrounding junk.
func validateGeminiKeyShape(key string) error {
	if key == "" {
		return errors.New("API key is required")
	}
	if strings.ContainsAny(key, " \t\r\n") {
		return errors.New("API key must not contain whitespace")
	}
	if len(key) < 20 || len(key) > 200 {
		return errors.New("API key length looks wrong; paste the full key from Google AI Studio")
	}
	return nil
}

// readEnvVar returns the value of name from a dotenv file, or "" if the file or
// key is absent. It handles `NAME=value` and `export NAME=value`, trims a
// single layer of surrounding quotes, and ignores comments and blank lines.
func readEnvVar(path, name string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		k, v, ok := parseEnvLine(line)
		if ok && k == name {
			return v
		}
	}
	return ""
}

// writeEnvVar sets name=value in the dotenv file at path, preserving every
// other line. A value of "" removes the key. The file is written atomically at
// 0600 (it holds a secret) under a 0700 parent; an empty result deletes it.
func writeEnvVar(path, name, value string) error {
	var kept []string
	if data, err := os.ReadFile(path); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if k, _, ok := parseEnvLine(line); ok && k == name {
				continue // drop the existing entry; re-added below if setting
			}
			if strings.TrimSpace(line) == "" {
				continue
			}
			kept = append(kept, line)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if value != "" {
		kept = append(kept, name+"="+value)
	}
	if len(kept) == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	content := strings.Join(kept, "\n") + "\n"
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// parseEnvLine parses one dotenv line into (key, value, ok). ok is false for
// comments, blanks and malformed lines.
func parseEnvLine(line string) (string, string, bool) {
	t := strings.TrimSpace(line)
	if t == "" || strings.HasPrefix(t, "#") {
		return "", "", false
	}
	t = strings.TrimPrefix(t, "export ")
	eq := strings.IndexByte(t, '=')
	if eq <= 0 {
		return "", "", false
	}
	k := strings.TrimSpace(t[:eq])
	v := strings.TrimSpace(t[eq+1:])
	if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
		v = v[1 : len(v)-1]
	}
	return k, v, true
}

// --- Connect with Google (Pro subscription OAuth) ----------------------------
//
// gemini-cli's "Sign in with Google" is the only way to use a Gemini Code
// Assist / AI Pro subscription, but it runs an interactive loopback-redirect
// flow that a headless worker cannot complete. We reproduce that flow ourselves
// with gemini-cli's own public installed-app OAuth client (the exact client id,
// secret and scopes it embeds), so the tokens we mint are ones the Code Assist
// API accepts — then write them to $HOME/.gemini/oauth_creds.json, which
// gemini-cli loads as cached credentials and refreshes in place (verified in
// initOauthClient: valid cached creds are used non-interactively).
//
// The redirect is a loopback URL (all Google allows for this client), so Google
// sends the authorization code to the operator's *browser* localhost, which
// cannot reach the daemon. The operator therefore pastes the redirected URL
// back into the Web UI once; we extract the code and exchange it here. That one
// paste is the only manual step — the initial login and any later refresh-token
// rotation aside, runs are fully headless.

const (
	// gemini-cli's public installed-app OAuth client (packages/core, verified in
	// the vendored bundle). The "secret" is embedded in the shipped CLI and is
	// not confidential in the OAuth sense; reusing it is what makes the minted
	// tokens acceptable to the Code Assist backend.
	geminiOAuthClientID     = "681255809395-oo8ft2oprdrnp9e3aqf6av3hmdib135j.apps.googleusercontent.com"
	geminiOAuthClientSecret = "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"

	// A loopback redirect (the only kind Google accepts for this client). We
	// never bind it — the operator pastes the redirected URL back — but it must
	// be identical in the authorize request and the token exchange.
	geminiOAuthRedirectURI = "http://localhost:8976/oauth2callback"

	geminiOAuthAuthEndpoint  = "https://accounts.google.com/o/oauth2/v2/auth"
	geminiOAuthTokenEndpoint = "https://oauth2.googleapis.com/token"

	// geminiOAuthSessionTTL bounds how long a started-but-not-completed connect
	// flow stays valid before the pasted code is rejected.
	geminiOAuthSessionTTL = 15 * time.Minute
)

// geminiOAuthScopes are exactly gemini-cli's OAUTH_SCOPE.
var geminiOAuthScopes = []string{
	"https://www.googleapis.com/auth/cloud-platform",
	"https://www.googleapis.com/auth/userinfo.email",
	"https://www.googleapis.com/auth/userinfo.profile",
}

// geminiOAuthSession is one in-flight "Connect with Google" flow.
type geminiOAuthSession struct {
	verifier string // PKCE code_verifier
	state    string // CSRF state echoed back in the redirect
	started  time.Time
}

// geminiOAuthCreds is the on-disk shape of oauth_creds.json — the subset of the
// google-auth-library Credentials object gemini-cli reads back.
type geminiOAuthCreds struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	Scope        string `json:"scope,omitempty"`
	TokenType    string `json:"token_type,omitempty"`
	IDToken      string `json:"id_token,omitempty"`
	ExpiryDate   int64  `json:"expiry_date,omitempty"` // ms epoch
}

// OAuthStart begins a Connect-with-Google flow and returns the Google
// authorization URL for the operator to open. Any prior in-flight flow is
// superseded.
func (g *geminiAuth) OAuthStart() (string, error) {
	if g.home == "" {
		return "", errors.New("HOME is not set; cannot locate the Gemini config directory")
	}
	verifier, err := randToken(64)
	if err != nil {
		return "", err
	}
	state, err := randToken(24)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	g.oauthMu.Lock()
	g.oauthSess = &geminiOAuthSession{verifier: verifier, state: state, started: g.now()}
	g.oauthMu.Unlock()

	q := url.Values{
		"client_id":             {geminiOAuthClientID},
		"redirect_uri":          {geminiOAuthRedirectURI},
		"response_type":         {"code"},
		"scope":                 {strings.Join(geminiOAuthScopes, " ")},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {state},
		"access_type":           {"offline"}, // request a refresh_token
		"prompt":                {"consent"}, // force a refresh_token even on re-consent
	}
	slog.Info("started gemini Connect-with-Google flow", "component", "webui", "subsystem", "gemini-auth")
	return g.authEndpoint + "?" + q.Encode(), nil
}

// OAuthComplete finishes the flow from the redirected URL the operator pastes
// back, exchanges the code for tokens, and writes oauth_creds.json (+ selects
// oauth-personal auth) so gemini-cli uses the subscription headlessly.
func (g *geminiAuth) OAuthComplete(ctx context.Context, pastedURL string) (geminiAuthStatus, error) {
	g.oauthMu.Lock()
	sess := g.oauthSess
	g.oauthMu.Unlock()
	if sess == nil {
		return geminiAuthStatus{}, errors.New("no Connect-with-Google flow in progress — start one first")
	}
	if g.now().Sub(sess.started) > geminiOAuthSessionTTL {
		g.clearOAuth(sess)
		return geminiAuthStatus{}, errors.New("the Connect-with-Google flow expired — start again")
	}

	code, state, err := parseOAuthRedirect(pastedURL)
	if err != nil {
		return geminiAuthStatus{}, err
	}
	if state != sess.state {
		return geminiAuthStatus{}, errors.New("state mismatch — paste the URL from this reconnect, then retry")
	}

	tok, err := g.exchangeCode(ctx, code, sess.verifier)
	if err != nil {
		return geminiAuthStatus{}, err
	}
	if tok.RefreshToken == "" {
		// Without a refresh token the worker cannot stay authenticated past the
		// access token's ~1h life; fail loudly rather than write a creds file
		// that dies in an hour.
		return geminiAuthStatus{}, errors.New("no refresh token returned by Google; revoke the app's access at myaccount.google.com and connect again")
	}

	creds := geminiOAuthCreds{
		AccessToken:  tok.AccessToken,
		RefreshToken: tok.RefreshToken,
		Scope:        tok.Scope,
		TokenType:    tok.TokenType,
		IDToken:      tok.IDToken,
		ExpiryDate:   g.now().Add(time.Duration(tok.ExpiresIn) * time.Second).UnixMilli(),
	}
	// Hold g.mu around the on-disk writes so they don't race a concurrent
	// SetKey/Disconnect. Select the auth type first: if it fails (e.g. a
	// non-JSON settings.json), bail before writing creds, so we never leave
	// creds on disk with the auth type still pointing elsewhere.
	g.mu.Lock()
	if err := g.writeSelectedAuthType("oauth-personal"); err != nil {
		g.mu.Unlock()
		return geminiAuthStatus{}, err
	}
	if err := g.writeOAuthCreds(creds); err != nil {
		g.mu.Unlock()
		return geminiAuthStatus{}, err
	}
	g.mu.Unlock()

	g.clearOAuth(sess)
	slog.Info("gemini Connect-with-Google succeeded; wrote oauth_creds.json", "component", "webui", "subsystem", "gemini-auth")
	return g.Status(), nil
}

func (g *geminiAuth) clearOAuth(sess *geminiOAuthSession) {
	g.oauthMu.Lock()
	if g.oauthSess == sess {
		g.oauthSess = nil
	}
	g.oauthMu.Unlock()
}

// googleTokenResp is the token-endpoint response (success or error).
type googleTokenResp struct {
	AccessToken      string `json:"access_token"`
	ExpiresIn        int64  `json:"expires_in"`
	RefreshToken     string `json:"refresh_token"`
	Scope            string `json:"scope"`
	TokenType        string `json:"token_type"`
	IDToken          string `json:"id_token"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func (g *geminiAuth) exchangeCode(ctx context.Context, code, verifier string) (googleTokenResp, error) {
	ctx, cancel := context.WithTimeout(ctx, geminiValidateTimeout)
	defer cancel()
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {geminiOAuthClientID},
		"client_secret": {geminiOAuthClientSecret},
		"redirect_uri":  {geminiOAuthRedirectURI},
		"code_verifier": {verifier},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.tokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return googleTokenResp{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := g.httpClient.Do(req)
	if err != nil {
		return googleTokenResp{}, fmt.Errorf("token exchange request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var tr googleTokenResp
	if err := json.Unmarshal(body, &tr); err != nil {
		return googleTokenResp{}, fmt.Errorf("token endpoint returned unparseable response (HTTP %d)", resp.StatusCode)
	}
	if tr.Error != "" {
		// Google's error strings are safe to surface (no secrets); help the
		// operator distinguish a stale/reused code from a real failure.
		return googleTokenResp{}, fmt.Errorf("authorization code rejected by Google: %s", tr.Error)
	}
	if tr.AccessToken == "" {
		return googleTokenResp{}, fmt.Errorf("token endpoint returned no access token (HTTP %d)", resp.StatusCode)
	}
	return tr, nil
}

// writeOAuthCreds writes $HOME/.gemini/oauth_creds.json atomically at 0600.
func (g *geminiAuth) writeOAuthCreds(creds geminiOAuthCreds) error {
	if err := os.MkdirAll(g.geminiDir(), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(creds)
	if err != nil {
		return err
	}
	tmp := g.oauthCredsPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, g.oauthCredsPath())
}

// selectOAuthAuthType sets security.auth.selectedType=oauth-personal in
// $HOME/.gemini/settings.json (merging into any existing settings) so gemini-cli
// picks the subscription login rather than prompting or looking for an API key.
// writeSelectedAuthType sets security.auth.selectedType in
// $HOME/.gemini/settings.json so gemini-cli picks the right method
// deterministically: "oauth-personal" after a Google sign-in, "gemini-api-key"
// after saving a key, and "" to remove the key (reverting to gemini-cli's
// default resolution). Without this the two paths interfere — a leftover
// oauth-personal makes a later API key silently ignored, and vice versa.
//
// The existing file is merged, never blindly replaced: if it exists but is not
// plain JSON (gemini-cli allows JSON-with-comments), we refuse rather than
// clobber the operator's other settings — Go's encoder can neither parse the
// comments nor round-trip them.
func (g *geminiAuth) writeSelectedAuthType(value string) error {
	path := filepath.Join(g.geminiDir(), "settings.json")
	settings := map[string]any{}
	if data, err := os.ReadFile(path); err == nil {
		if len(strings.TrimSpace(string(data))) > 0 {
			if err := json.Unmarshal(data, &settings); err != nil {
				return fmt.Errorf("existing %s is not plain JSON (comments?); fix or remove it, then retry: %w", path, err)
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	sec, _ := settings["security"].(map[string]any)
	if sec == nil {
		sec = map[string]any{}
		settings["security"] = sec
	}
	auth, _ := sec["auth"].(map[string]any)
	if auth == nil {
		auth = map[string]any{}
		sec["auth"] = auth
	}
	if value == "" {
		delete(auth, "selectedType")
		if len(auth) == 0 {
			delete(sec, "auth")
		}
		if len(sec) == 0 {
			delete(settings, "security")
		}
	} else {
		auth["selectedType"] = value
	}

	out, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(g.geminiDir(), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(out, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// parseOAuthRedirect pulls code+state out of the URL the operator pastes. It
// accepts the full redirected URL, a bare "localhost:8976/...?..." (no scheme),
// or just the "code=...&state=..." query string.
func parseOAuthRedirect(pasted string) (code, state string, err error) {
	pasted = strings.TrimSpace(pasted)
	if pasted == "" {
		return "", "", errors.New("paste the URL your browser was redirected to")
	}
	var q url.Values
	if u, e := url.Parse(pasted); e == nil && u.RawQuery != "" {
		q = u.Query()
	} else {
		// Fall back to treating the input as a raw query string.
		raw := pasted
		if i := strings.IndexByte(raw, '?'); i >= 0 {
			raw = raw[i+1:]
		}
		q, _ = url.ParseQuery(raw)
	}
	if e := q.Get("error"); e != "" {
		return "", "", fmt.Errorf("sign-in returned an error: %s", e)
	}
	code = q.Get("code")
	state = q.Get("state")
	if code == "" {
		return "", "", errors.New("no authorization code found in the pasted URL")
	}
	return code, state, nil
}

// randToken returns n bytes of crypto-random data as a URL-safe string.
func randToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// --- HTTP handlers -----------------------------------------------------------

// handleGeminiAuthStatus (GET /api/v1/gemini-auth) reports whether a Gemini API
// key is stored, so the SPA can show the reconnect banner and page.
func (s *Server) handleGeminiAuthStatus(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticatedPrincipal(r); !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	writeJSON(w, http.StatusOK, s.geminiAuth.Status())
}

// handleGeminiAuthKey (POST /api/v1/gemini-auth/key) stores a pasted API key
// and returns the refreshed status.
func (s *Server) handleGeminiAuthKey(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticatedPrincipal(r); !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var req struct {
		APIKey string `json:"apiKey"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	st, err := s.geminiAuth.SetKey(r.Context(), req.APIKey)
	if err != nil {
		if errors.Is(err, errKeyRejected) {
			writeJSONError(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// handleGeminiAuthDisconnect (POST /api/v1/gemini-auth/disconnect) removes the
// stored API key.
func (s *Server) handleGeminiAuthDisconnect(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticatedPrincipal(r); !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	st, err := s.geminiAuth.Disconnect()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// handleGeminiAuthOAuthStart (POST /api/v1/gemini-auth/oauth/start) begins the
// Connect-with-Google flow and returns the Google authorization URL.
func (s *Server) handleGeminiAuthOAuthStart(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticatedPrincipal(r); !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	authURL, err := s.geminiAuth.OAuthStart()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": authURL})
}

// handleGeminiAuthOAuthCallback (POST /api/v1/gemini-auth/oauth/callback)
// completes the flow from the redirected URL the operator pastes back.
func (s *Server) handleGeminiAuthOAuthCallback(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticatedPrincipal(r); !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var req struct {
		RedirectURL string `json:"redirectUrl"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	st, err := s.geminiAuth.OAuthComplete(r.Context(), req.RedirectURL)
	if err != nil {
		// These failures are operator-actionable (bad/expired paste, state
		// mismatch, no refresh token) rather than an upstream fault, so 400.
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}
