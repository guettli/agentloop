// Package forgeauth verifies a forge Personal Access Token (PAT) by calling
// the forge's "current user" endpoint and resolving the login it authenticates
// as.
//
// agentloop's interactive UI executes mutations with the user's PAT (so a
// comment shows up authored by the real user, not the bot). Before a PAT is
// stored, the daemon confirms it is live and learns which forge login it maps
// to — that login is the identity authorization is checked against. This
// package is the small, provider-aware HTTP shim that does the confirmation;
// the heavier github.com/git-pkgs/forge client has no current-user call.
package forgeauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/tracker"
	"github.com/guettli/agentloop/internal/webui/store"
)

// ErrInvalidToken is returned when the forge rejects the PAT (HTTP 401/403).
// Callers map it to a 4xx "bad token" so the SPA can prompt for reconnection,
// distinct from a transient forge outage (which surfaces as a generic error).
var ErrInvalidToken = errors.New("forge rejected the token")

// ErrUnauthorized is the HTTP 401 case of ErrInvalidToken (errors.Is matches
// both): the PAT itself is invalid, revoked or expired. A 403 can also be a
// transient rate limit, so background re-verification keys off this one only.
var ErrUnauthorized = fmt.Errorf("%w: 401 unauthorized", ErrInvalidToken)

// Identity is the result of a successful PAT verification.
type Identity struct {
	// Login is the forge username the PAT authenticates as.
	Login string
	// Scopes is the set of token scopes the forge reported, best effort. Empty
	// when the forge does not expose them (Gitea/GitLab PATs).
	Scopes []string
	// ExpiresAt is the PAT's expiry from GitHub's
	// github-authentication-token-expiration header. Zero when the forge does
	// not report one (a non-expiring token, Gitea/GitLab).
	ExpiresAt time.Time
}

// Verifier resolves a PAT to its forge identity. The zero value is usable and
// uses http.DefaultClient with a short timeout; tests set BaseURLOverride to
// point every request at an httptest server.
type Verifier struct {
	// HTTPClient overrides the client used for requests. nil uses a client
	// with DefaultTimeout.
	HTTPClient *http.Client
	// BaseURLOverride, when non-empty, replaces the computed API base for
	// every provider. Used by tests; never set in production.
	BaseURLOverride string
}

// DefaultTimeout bounds a single current-user round-trip so a hung forge does
// not block a connect request indefinitely.
const DefaultTimeout = 10 * time.Second

func (v *Verifier) client() *http.Client {
	if v.HTTPClient != nil {
		return v.HTTPClient
	}
	return &http.Client{Timeout: DefaultTimeout}
}

// Verify calls the current-user endpoint for provider at domain using token and
// returns the resolved identity. provider must be one of store.ForgeProvider*.
func (v *Verifier) Verify(ctx context.Context, provider, domain, token string) (*Identity, error) {
	domain = strings.TrimSpace(domain)
	token = strings.TrimSpace(token)
	if domain == "" {
		return nil, errors.New("forge domain is required")
	}
	if token == "" {
		return nil, errors.New("forge token is required")
	}
	switch provider {
	case store.ForgeProviderGitHub:
		return v.verifyGitHub(ctx, domain, token)
	case store.ForgeProviderGitea:
		return v.verifyGitea(ctx, domain, token)
	case store.ForgeProviderGitLab:
		return v.verifyGitLab(ctx, domain, token)
	default:
		return nil, fmt.Errorf("unknown forge provider %q (want %q, %q or %q)",
			provider, store.ForgeProviderGitHub, store.ForgeProviderGitea, store.ForgeProviderGitLab)
	}
}

func (v *Verifier) base(computed string) string {
	if v.BaseURLOverride != "" {
		return strings.TrimRight(v.BaseURLOverride, "/")
	}
	return strings.TrimRight(computed, "/")
}

func (v *Verifier) verifyGitHub(ctx context.Context, domain, token string) (*Identity, error) {
	computed := "https://api.github.com"
	if domain != "github.com" {
		computed = "https://" + domain + "/api/v3"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.base(computed)+"/user", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := v.do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkStatus(resp); err != nil {
		return nil, err
	}
	var body struct {
		Login string `json:"login"`
	}
	if err := decode(resp, &body); err != nil {
		return nil, err
	}
	if body.Login == "" {
		return nil, errors.New("forge returned an empty login")
	}
	id := &Identity{Login: body.Login, Scopes: parseScopes(resp.Header.Get("X-OAuth-Scopes"))}
	if exp, ok := tracker.ParseTokenExpiry(resp.Header.Get(tracker.TokenExpiryHeader)); ok {
		id.ExpiresAt = exp
	}
	return id, nil
}

func (v *Verifier) verifyGitea(ctx context.Context, domain, token string) (*Identity, error) {
	computed := "https://" + domain + "/api/v1"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.base(computed)+"/user", nil)
	if err != nil {
		return nil, err
	}
	// Gitea/Forgejo accept both "token <pat>" and "Bearer <pat>"; use Bearer
	// for parity with GitHub.
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := v.do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkStatus(resp); err != nil {
		return nil, err
	}
	var body struct {
		Login string `json:"login"`
	}
	if err := decode(resp, &body); err != nil {
		return nil, err
	}
	if body.Login == "" {
		return nil, errors.New("forge returned an empty login")
	}
	return &Identity{Login: body.Login}, nil
}

func (v *Verifier) verifyGitLab(ctx context.Context, domain, token string) (*Identity, error) {
	computed := "https://" + domain + "/api/v4"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.base(computed)+"/user", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := v.do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkStatus(resp); err != nil {
		return nil, err
	}
	var body struct {
		Username string `json:"username"`
	}
	if err := decode(resp, &body); err != nil {
		return nil, err
	}
	if body.Username == "" {
		return nil, errors.New("forge returned an empty username")
	}
	return &Identity{Login: body.Username}, nil
}

func (v *Verifier) do(req *http.Request) (*http.Response, error) {
	resp, err := v.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("contact forge: %w", err)
	}
	return resp, nil
}

// checkStatus maps a forge response status to an error: 401/403 → ErrInvalidToken,
// any other non-2xx → a generic error carrying a short snippet of the body.
func checkStatus(resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return ErrUnauthorized
	}
	if resp.StatusCode == http.StatusForbidden {
		return ErrInvalidToken
	}
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	return fmt.Errorf("forge current-user endpoint returned %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
}

func decode(resp *http.Response, v any) error {
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v); err != nil {
		return fmt.Errorf("decode forge response: %w", err)
	}
	return nil
}

// parseScopes splits GitHub's comma-separated X-OAuth-Scopes header into a
// trimmed, non-empty slice.
func parseScopes(header string) []string {
	if strings.TrimSpace(header) == "" {
		return nil
	}
	var out []string
	for _, s := range strings.Split(header, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}
