// Package ghapp mints short-lived GitHub App installation tokens that are
// limited to one repository and a fixed set of permissions (issue #1623).
//
// The leader uses it to hand each worker a token for exactly the repo the
// worker runs on, instead of one shared PAT that can push everywhere. GitHub
// lets the minting call narrow both the repositories and the permissions of
// an installation, so even an installation that covers many repos (or grants
// more) yields a single-repo token with only WorkerPermissions.
//
// Only the standard library is used: the App JWT is a plain RS256 JWT.
package ghapp

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// DefaultBaseURL is the GitHub REST API root. GitHub Enterprise Server uses
// https://<host>/api/v3.
const DefaultBaseURL = "https://api.github.com"

// WorkerPermissions is what a worker token may do: push branches, open and
// update PRs, comment on issues, and read CI results. Deliberately absent:
// workflows (no edits under .github/workflows), packages (no image pushes),
// administration. GitHub refuses the mint if the App lacks one of these.
var WorkerPermissions = map[string]string{
	"contents":      "write",
	"pull_requests": "write",
	"issues":        "write",
	"checks":        "read",
	"actions":       "read",
	"metadata":      "read",
}

// refreshBefore is how long before expiry a cached token is replaced. A
// caller gets a token that is valid for at least this long, so callers must
// fetch a token per use (per git push, per gh call) rather than once per run:
// GitHub issues tokens for one hour and runs can be longer.
const refreshBefore = 10 * time.Minute

// ErrNotInstalled means the App has no installation that covers the repo.
var ErrNotInstalled = errors.New("ghapp: the GitHub App is not installed on this repository")

// ErrWiderGrant means GitHub answered with a token that covers more than the
// one repository or more than WorkerPermissions; it is refused.
var ErrWiderGrant = errors.New("ghapp: token grants more than requested")

// Token is an installation access token. Its String, GoString and LogValue
// hide the secret, so printing or logging a Token never leaks it; use Value
// explicitly where the secret is needed.
type Token struct {
	Value   string
	Expires time.Time
	// Permissions and Repositories are what GitHub says the token grants
	// (full names, e.g. "guettli/agentloop"), for checks and logs.
	Permissions  map[string]string
	Repositories []string
}

func (t Token) String() string {
	return fmt.Sprintf("ghapp.Token{repositories: %v, expires: %s, value: [redacted]}", t.Repositories, t.Expires.Format(time.RFC3339))
}

// GoString covers %#v.
func (t Token) GoString() string { return t.String() }

// LogValue covers slog.
func (t Token) LogValue() slog.Value { return slog.StringValue(t.String()) }

// clone returns a copy that shares no map or slice with t, so a caller cannot
// change the cached token.
func (t Token) clone() Token {
	t.Permissions = maps.Clone(t.Permissions)
	t.Repositories = slices.Clone(t.Repositories)
	return t
}

// Minter mints and caches per-repo installation tokens. It is safe for
// concurrent use.
type Minter struct {
	appID   string
	key     *rsa.PrivateKey
	baseURL string
	client  *http.Client
	now     func() time.Time

	mu     sync.Mutex
	tokens map[string]Token // "owner/repo" lower-cased -> token

	// flight makes concurrent requests for the same repo share one mint,
	// while different repos mint in parallel and never wait on each other.
	flight singleflight.Group
}

// Option configures a Minter.
type Option func(*Minter)

// WithBaseURL sets the REST API root (GitHub Enterprise Server, tests).
func WithBaseURL(u string) Option {
	return func(m *Minter) { m.baseURL = strings.TrimRight(u, "/") }
}

// New returns a Minter for the App appID, signing with the PEM-encoded RSA
// private key (PKCS#1 "RSA PRIVATE KEY", as GitHub downloads it, or PKCS#8).
func New(appID string, keyPEM []byte, opts ...Option) (*Minter, error) {
	if strings.TrimSpace(appID) == "" {
		return nil, errors.New("ghapp: app ID must not be empty")
	}
	key, err := parseKey(keyPEM)
	if err != nil {
		return nil, err
	}
	m := &Minter{
		appID:   strings.TrimSpace(appID),
		key:     key,
		baseURL: DefaultBaseURL,
		client:  &http.Client{Timeout: 30 * time.Second},
		now:     time.Now,
		tokens:  map[string]Token{},
	}
	for _, o := range opts {
		o(m)
	}
	return m, nil
}

// NewFromFile is New with the key read from keyFile.
func NewFromFile(appID, keyFile string, opts ...Option) (*Minter, error) {
	b, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, fmt.Errorf("ghapp: read private key: %w", err)
	}
	return New(appID, b, opts...)
}

func parseKey(keyPEM []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return nil, errors.New("ghapp: private key is not PEM")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("ghapp: parse private key: %w", err)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("ghapp: private key is not RSA")
	}
	return rk, nil
}

// namePart is what GitHub allows in an owner or repository name. "." and ".."
// are rejected separately: they would change the meaning of the API path.
var namePart = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

func validName(s string) bool {
	return namePart.MatchString(s) && s != "." && s != ".."
}

// Token returns an installation token for owner/repo only, with
// WorkerPermissions. A cached token is reused while it is valid for at least
// refreshBefore. Concurrent calls for the same repo share one mint.
func (m *Minter) Token(ctx context.Context, owner, repo string) (Token, error) {
	if !validName(owner) || !validName(repo) {
		return Token{}, fmt.Errorf("ghapp: invalid repository %q/%q", owner, repo)
	}
	key := strings.ToLower(owner + "/" + repo)
	if t, ok := m.cached(key); ok {
		return t.clone(), nil
	}
	// The shared mint must not die with whichever caller started it, so it
	// runs detached (bounded by the HTTP client timeout); each caller still
	// stops waiting when its own ctx ends.
	ch := m.flight.DoChan(key, func() (any, error) {
		if t, ok := m.cached(key); ok {
			return t, nil // another flight finished while we waited
		}
		t, err := m.fetch(context.WithoutCancel(ctx), owner, repo)
		if err != nil {
			return Token{}, err
		}
		m.mu.Lock()
		m.tokens[key] = t
		m.mu.Unlock()
		return t, nil
	})
	select {
	case <-ctx.Done():
		return Token{}, ctx.Err()
	case r := <-ch:
		if r.Err != nil {
			return Token{}, r.Err
		}
		return r.Val.(Token).clone(), nil
	}
}

func (m *Minter) cached(key string) (Token, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tokens[key]
	if !ok || !m.now().Add(refreshBefore).Before(t.Expires) {
		return Token{}, false
	}
	return t, true
}

func (m *Minter) fetch(ctx context.Context, owner, repo string) (Token, error) {
	jwt, err := m.appJWT()
	if err != nil {
		return Token{}, err
	}
	instID, err := m.installationID(ctx, jwt, owner, repo)
	if err != nil {
		return Token{}, err
	}
	t, err := m.mint(ctx, jwt, instID, repo)
	if err != nil {
		return Token{}, err
	}
	if err := checkGrant(t, owner, repo); err != nil {
		return Token{}, err
	}
	return t, nil
}

// checkGrant fails unless GitHub's answer says the token covers exactly
// owner/repo and no permission beyond WorkerPermissions. The narrowing is the
// point of this package, so it is checked rather than assumed.
func checkGrant(t Token, owner, repo string) error {
	if len(t.Repositories) != 1 || !strings.EqualFold(t.Repositories[0], owner+"/"+repo) {
		return fmt.Errorf("%w: token for %s/%s covers repositories %v, want exactly that one", ErrWiderGrant, owner, repo, t.Repositories)
	}
	for perm, level := range t.Permissions {
		want, ok := WorkerPermissions[perm]
		if !ok || (level == "write" && want != "write") {
			return fmt.Errorf("%w: token for %s/%s grants %s: %s, beyond the worker permissions", ErrWiderGrant, owner, repo, perm, level)
		}
	}
	return nil
}

// Revoke invalidates t at GitHub (DELETE /installation/token). Use it for a
// token minted only to check the setup.
func (m *Minter) Revoke(ctx context.Context, t Token) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, m.baseURL+"/installation/token", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+t.Value)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := m.client.Do(req)
	if err != nil {
		return fmt.Errorf("ghapp: revoke token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("ghapp: revoke token: HTTP %d", resp.StatusCode)
	}
	return nil
}

// appJWT returns the App's RS256 JWT. iat is backdated a minute for clock
// skew; GitHub caps the lifetime at ten minutes.
func (m *Minter) appJWT() (string, error) {
	now := m.now()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, err := json.Marshal(map[string]any{
		"iat": now.Add(-time.Minute).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": m.appID,
	})
	if err != nil {
		return "", err
	}
	signing := header + "." + base64.RawURLEncoding.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, m.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", fmt.Errorf("ghapp: sign JWT: %w", err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func (m *Minter) installationID(ctx context.Context, jwt, owner, repo string) (int64, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/installation", m.baseURL, url.PathEscape(owner), url.PathEscape(repo))
	var out struct {
		ID int64 `json:"id"`
	}
	status, err := m.do(ctx, http.MethodGet, u, jwt, nil, &out)
	if status == http.StatusNotFound {
		return 0, fmt.Errorf("%w: %s/%s", ErrNotInstalled, owner, repo)
	}
	if err != nil {
		return 0, err
	}
	if out.ID == 0 {
		return 0, fmt.Errorf("ghapp: installation lookup for %s/%s returned no id", owner, repo)
	}
	return out.ID, nil
}

func (m *Minter) mint(ctx context.Context, jwt string, instID int64, repo string) (Token, error) {
	body, err := json.Marshal(map[string]any{
		"repositories": []string{repo},
		"permissions":  WorkerPermissions,
	})
	if err != nil {
		return Token{}, err
	}
	u := fmt.Sprintf("%s/app/installations/%d/access_tokens", m.baseURL, instID)
	var out struct {
		Token        string            `json:"token"`
		ExpiresAt    time.Time         `json:"expires_at"`
		Permissions  map[string]string `json:"permissions"`
		Repositories []struct {
			FullName string `json:"full_name"`
		} `json:"repositories"`
	}
	if _, err := m.do(ctx, http.MethodPost, u, jwt, body, &out); err != nil {
		return Token{}, err
	}
	if out.Token == "" || out.ExpiresAt.IsZero() {
		return Token{}, errors.New("ghapp: access token response is missing token or expires_at")
	}
	t := Token{Value: out.Token, Expires: out.ExpiresAt, Permissions: out.Permissions}
	for _, r := range out.Repositories {
		t.Repositories = append(t.Repositories, r.FullName)
	}
	return t, nil
}

// do sends one API request authenticated with the App JWT and decodes a 2xx
// JSON answer into out. It returns the HTTP status (0 if no response).
func (m *Minter) do(ctx context.Context, method, u, jwt string, body []byte, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("ghapp: %s %s: %w", method, req.URL.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("ghapp: read %s %s: %w", method, req.URL.Path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &e)
		return resp.StatusCode, fmt.Errorf("ghapp: %s %s: HTTP %d: %s", method, req.URL.Path, resp.StatusCode, e.Message)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return resp.StatusCode, fmt.Errorf("ghapp: decode %s %s: %w", method, req.URL.Path, err)
	}
	return resp.StatusCode, nil
}
