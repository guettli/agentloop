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
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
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
// caller gets a token that is valid for at least this long. GitHub issues
// tokens for one hour.
const refreshBefore = 10 * time.Minute

// ErrNotInstalled means the App has no installation that covers the repo.
var ErrNotInstalled = errors.New("ghapp: the GitHub App is not installed on this repository")

// Token is an installation access token.
type Token struct {
	Value   string
	Expires time.Time
	// Permissions and Repositories are what GitHub says the token grants
	// (full names, e.g. "guettli/agentloop"), for checks and logs.
	Permissions  map[string]string
	Repositories []string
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
	tokens map[string]Token // "owner/repo" -> token
}

// Option configures a Minter.
type Option func(*Minter)

// WithBaseURL sets the REST API root (GitHub Enterprise Server, tests).
func WithBaseURL(u string) Option {
	return func(m *Minter) { m.baseURL = strings.TrimRight(u, "/") }
}

// WithHTTPClient sets the HTTP client.
func WithHTTPClient(c *http.Client) Option {
	return func(m *Minter) { m.client = c }
}

// WithClock sets the clock (tests).
func WithClock(now func() time.Time) Option {
	return func(m *Minter) { m.now = now }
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

// Token returns an installation token for owner/repo only, with
// WorkerPermissions. A cached token is reused while it is valid for at least
// refreshBefore.
func (m *Minter) Token(ctx context.Context, owner, repo string) (Token, error) {
	if owner == "" || repo == "" || strings.Contains(owner, "/") || strings.Contains(repo, "/") {
		return Token{}, fmt.Errorf("ghapp: invalid repository %q/%q", owner, repo)
	}
	key := strings.ToLower(owner + "/" + repo)
	m.mu.Lock()
	defer m.mu.Unlock() // serialise mints per Minter: one fetch per repo, not a stampede
	if t, ok := m.tokens[key]; ok && m.now().Add(refreshBefore).Before(t.Expires) {
		return t, nil
	}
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
	m.tokens[key] = t
	return t, nil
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
