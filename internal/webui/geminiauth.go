package webui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Gemini CLI (the agent acpx launches for `agent: gemini` via `gemini --acp`)
// has no scriptable "login" and no paste-a-code OAuth flow: its "Sign in with
// Google" path only runs in an interactive terminal and completes over a
// loopback redirect the operator's browser cannot reach on a headless leader
// (verified against gemini-cli 0.60.0). So unlike Claude — which reconnects by
// driving `claude auth login` under a pty (see claudeauth.go) — Gemini
// authenticates non-interactively with an **API key** from Google AI Studio.
//
// geminiAuth persists that key where the CLI reads it: $HOME/.gemini/.env as
// GEMINI_API_KEY. The .gemini directory is part of runstore.CredentialEntries,
// so the key rides the same fleet-global credential blob a PV-free worker pulls
// from the leader (issue #1089) — no separate Kubernetes Secret. The worker
// must run gemini with GEMINI_CLI_TRUST_WORKSPACE=true (set in the gemini tool's
// acpx-config env) so the CLI trusts the clone and loads ~/.gemini/.env.
//
// There is no session or child process to manage, so this is a plain
// read/validate/write of one file — the reconnect page just needs a status and
// a "save key" action mirroring the Claude page's shape.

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

	mu  sync.Mutex
	now func() time.Time
}

func newGeminiAuth() *geminiAuth {
	return &geminiAuth{
		home:            os.Getenv("HOME"),
		validateBaseURL: defaultGeminiValidateBaseURL,
		httpClient:      &http.Client{Timeout: geminiValidateTimeout},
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
	slog.Info("removed gemini API key", "component", "webui", "subsystem", "gemini-auth")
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
