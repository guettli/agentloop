package store

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// TokenPlaintextPrefix marks an AgentLoop API token so operators and secret
// scanners can recognise it at a glance. Tokens minted by NewToken always
// carry this prefix; everything after it is high-entropy random bytes.
const TokenPlaintextPrefix = "agl_"

// Token scopes. Read-only tokens see every GET endpoint on /api/v1 but are
// refused on action endpoints (anything that mutates state). Act tokens carry
// both privileges.
//
// TokenScopeConfig is a narrow slice of act, for automation that should edit
// loop configuration and nothing else: the acpx-config and prompt endpoints. It
// exists because act still gates 28 endpoints, three of which escalate — it mints
// successor tokens, it approves pending passkey registrations, and a passkey
// buys a cookie session that skips scope checks altogether — so handing act to
// an unattended consumer hands it permanent operator access (issue #1343 Q2).
//
// act implies config (see principal.hasScope in apiv1.go); config does NOT
// imply act. The implication lives in Go rather than the spec because
// oapi-codegen emits one BearerAuthScopes context value per operation and the
// middleware requires all of it, so OpenAPI's alternative security
// requirements ("act OR config") collapse to whichever is written last.
// Without the implication, retagging those endpoints would break every
// existing act token.
//
// TokenScopeSSH only opens the SSH tunnel to the owner's IDE workspaces
// (#1516 B2), for the token `agentloop ssh-proxy` keeps on a developer's
// machine. act implies ssh, the same way as config. A token asked for with
// ssh alone does not get read either, and authenticates on the tunnel only
// (SSHOnly; webui's authenticatedPrincipal enforces it), so a stolen laptop
// token reaches nothing but its owner's workspaces.
const (
	TokenScopeRead   = "read"
	TokenScopeAct    = "act"
	TokenScopeConfig = "config"
	TokenScopeSSH    = "ssh"
)

// tokenIDPattern restricts the public token ID alphabet so a path traversal in
// `tokens/<id>.json` is impossible.
var tokenIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// tokenNamePattern is intentionally permissive — the label is operator-facing
// text that the SPA renders, not a path component.
var tokenNamePattern = regexp.MustCompile(`^[\p{L}\p{N} ._:@/+-]{1,128}$`)

// Token records one API token. The plaintext is never persisted — only its
// SHA-256 hash. The plaintext is shown to the operator exactly once, at
// creation, and is irrecoverable afterwards.
type Token struct {
	// ID is the short opaque identifier surfaced to operators; it names the
	// on-disk file and is the argument to revoke.
	ID string `json:"id"`

	// Hash is the hex-encoded SHA-256 of the plaintext token, including the
	// `agl_` prefix. Stored as hex so the file is human-inspectable.
	Hash string `json:"hash"`

	// Username records which operator created the token. Used to display the
	// owner in listings and to bind the API request to a real user.
	Username string `json:"username"`

	// Name is the operator-typed label ("ci ingest", "laptop", …).
	Name string `json:"name"`

	// Scopes is the set of permissions the token carries. Always contains
	// "read"; may also contain "act".
	Scopes []string `json:"scopes"`

	// CreatedAt is when the operator minted the token.
	CreatedAt time.Time `json:"createdAt"`

	// ExpiresAt is the absolute expiry. Zero means the token never expires
	// (the operator must explicitly revoke it).
	ExpiresAt time.Time `json:"expiresAt,omitempty"`

	// LastUsedAt is updated lazily on a successful authentication and is
	// surfaced in listings so operators can spot stale credentials. Zero
	// when the token has never authenticated.
	LastUsedAt time.Time `json:"lastUsedAt,omitempty"`
}

// HasScope reports whether the token carries the named scope.
func (t *Token) HasScope(scope string) bool {
	for _, s := range t.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// NewToken mints a fresh API token, persists the record (hash only) and
// returns both the freshly-saved record and the one-time plaintext. The
// plaintext carries the `agl_` prefix and ~256 bits of entropy.
//
// expiresAt is the wall-clock expiry; pass time.Time{} to mint a token that
// never expires.
func (s *Store) NewToken(username, name string, scopes []string, expiresAt, now time.Time) (*Token, string, error) {
	if err := ValidateUsername(username); err != nil {
		return nil, "", err
	}
	if !tokenNamePattern.MatchString(name) {
		return nil, "", fmt.Errorf("token name %q must match %s", name, tokenNamePattern)
	}
	cleanScopes, err := normaliseScopes(scopes)
	if err != nil {
		return nil, "", err
	}
	id, err := randomTokenID()
	if err != nil {
		return nil, "", err
	}
	secret, err := randomToken(32)
	if err != nil {
		return nil, "", err
	}
	plaintext := TokenPlaintextPrefix + secret
	hash := hashToken(plaintext)
	t := &Token{
		ID:        id,
		Hash:      hash,
		Username:  username,
		Name:      name,
		Scopes:    cleanScopes,
		CreatedAt: now,
		ExpiresAt: expiresAt,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := writeJSON(s.tokenPath(id), t); err != nil {
		return nil, "", err
	}
	return t, plaintext, nil
}

// LookupToken resolves a plaintext bearer string back to its persisted record,
// updating LastUsedAt on success. Returns (nil, false, nil) for unknown,
// expired or invalid plaintexts — callers must not distinguish these so a
// caller cannot use response timing as an oracle for which case applies.
func (s *Store) LookupToken(plaintext string, now time.Time) (*Token, bool, error) {
	if plaintext == "" {
		return nil, false, nil
	}
	wantHash := hashToken(plaintext)
	s.mu.Lock()
	defer s.mu.Unlock()
	// Environment-declared tokens first: they never expire, have no file to
	// read, and are the cheapest check on the path. See bootstraptoken.go.
	if t := s.lookupBootstrapLocked(wantHash, now); t != nil {
		return t, true, nil
	}
	// Fast path: a recent positive lookup is served from memory, avoiding the
	// per-request directory scan. Expiry is re-checked against now.
	if e, ok := s.tokenCache[wantHash]; ok && now.Sub(e.cachedAt) < authCacheTTL {
		if !e.token.ExpiresAt.IsZero() && now.After(e.token.ExpiresAt) {
			delete(s.tokenCache, wantHash)
			return nil, false, nil
		}
		t := e.token
		if err := s.touchTokenLocked(&t, now); err != nil {
			return nil, false, err
		}
		s.tokenCache[wantHash] = tokenCacheEntry{token: t, cachedAt: e.cachedAt}
		return &t, true, nil
	}
	dir := filepath.Join(s.dir, "tokens")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		var t Token
		ok, err := readJSON(filepath.Join(dir, e.Name()), &t)
		if err != nil || !ok {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(t.Hash), []byte(wantHash)) != 1 {
			continue
		}
		if !t.ExpiresAt.IsZero() && now.After(t.ExpiresAt) {
			return nil, false, nil
		}
		if err := s.touchTokenLocked(&t, now); err != nil {
			return nil, false, err
		}
		s.tokenCache[wantHash] = tokenCacheEntry{token: t, cachedAt: now}
		return &t, true, nil
	}
	return nil, false, nil
}

// touchTokenLocked records now as t's LastUsedAt, flushing the token file at
// most once per lastUsedThrottle. On a throttled call t.LastUsedAt is left at
// its last-persisted value so the returned record and the cache stay in sync
// with disk. Must be called with s.mu held.
func (s *Store) touchTokenLocked(t *Token, now time.Time) error {
	if last, ok := s.lastUsedWrite[t.ID]; ok && now.Sub(last) < lastUsedThrottle {
		return nil
	}
	t.LastUsedAt = now
	if err := writeJSON(s.tokenPath(t.ID), t); err != nil {
		return err
	}
	s.lastUsedWrite[t.ID] = now
	return nil
}

// GetToken returns the token record for id, or (nil, false) if no such token
// exists. The plaintext is unrecoverable; this is the metadata only.
func (s *Store) GetToken(id string) (*Token, bool, error) {
	if !tokenIDPattern.MatchString(id) {
		return nil, false, fmt.Errorf("token id %q must match %s", id, tokenIDPattern)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Environment-declared tokens have no token file; resolve them from the
	// declaration so every accessor agrees on what exists. Without this, a token
	// ListTokens reports and DeleteToken special-cases would read as not-found.
	s.refreshBootstrapLocked()
	for _, b := range s.bootstrap {
		if b.ID() == id {
			// Same impersonation guard as the auth path and the listing: a
			// declaration that cannot authenticate is not a live credential, and
			// reporting it as one is how an operator ends up trusting it.
			if ok, uerr := s.userExistsLocked(b.Username); uerr != nil || ok {
				return nil, false, nil
			}
			t := b.token(s.bootstrapAt)
			if used, ok := s.bootstrapLastUsed[b.Name]; ok {
				t.LastUsedAt = used
			}
			return t, true, nil
		}
	}
	var t Token
	ok, err := readJSON(s.tokenPath(id), &t)
	if err != nil || !ok {
		return nil, ok, err
	}
	return &t, true, nil
}

// ListTokens returns every persisted token, sorted by CreatedAt newest-first
// then by ID for deterministic ordering.
func (s *Store) ListTokens() ([]*Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Environment-declared tokens are included so the listing is a complete
	// inventory of what can authenticate, not just of what was minted here.
	tokens := s.bootstrapTokensLocked()
	dir := filepath.Join(s.dir, "tokens")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return tokens, nil
	}
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		var t Token
		ok, err := readJSON(filepath.Join(dir, e.Name()), &t)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		tokens = append(tokens, &t)
	}
	sort.Slice(tokens, func(i, j int) bool {
		if !tokens[i].CreatedAt.Equal(tokens[j].CreatedAt) {
			return tokens[i].CreatedAt.After(tokens[j].CreatedAt)
		}
		return tokens[i].ID < tokens[j].ID
	})
	return tokens, nil
}

// DeleteToken removes the token with the given id. Missing tokens return
// fs.ErrNotExist so callers can map the case to HTTP 404.
func (s *Store) DeleteToken(id string) error {
	// Checked before the pattern so the operator gets the reason rather than a
	// 404 that would imply the credential is gone when it still authenticates.
	// Only for an id that is ACTUALLY declared: answering "declared in the
	// environment, go remove it and restart" for `bootstrap-typo`, which is
	// declared nowhere, sends the operator after a credential that does not exist.
	// An undeclared id falls through to the normal not-found path.
	if strings.HasPrefix(id, BootstrapTokenIDPrefix) && s.isDeclaredBootstrapID(id) {
		return s.bootstrapImmutableError()
	}
	if !tokenIDPattern.MatchString(id) {
		return fmt.Errorf("token id %q must match %s", id, tokenIDPattern)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := os.Remove(s.tokenPath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return fs.ErrNotExist
	}
	s.evictTokenLocked(id)
	return err
}

// evictTokenLocked drops any cached lookup and throttle bookkeeping for the
// token with the given ID, so a revocation takes effect immediately. The cache
// is keyed by hash, so this scans it; the cache only ever holds a handful of
// active tokens. Must be called with s.mu held.
func (s *Store) evictTokenLocked(id string) {
	for hash, e := range s.tokenCache {
		if e.token.ID == id {
			delete(s.tokenCache, hash)
		}
	}
	delete(s.lastUsedWrite, id)
}

func (s *Store) tokenPath(id string) string {
	return filepath.Join(s.dir, "tokens", id+".json")
}

// normaliseScopes returns the deduplicated, validated scope set. "read" is
// always added, except to a token asked for with ssh alone (TokenScopeSSH); unknown scopes are an error so a typo cannot silently widen a
// token's privileges.
func normaliseScopes(in []string) ([]string, error) {
	if len(in) > 0 {
		sshOnly := true
		for _, s := range in {
			sshOnly = sshOnly && s == TokenScopeSSH
		}
		if sshOnly {
			return []string{TokenScopeSSH}, nil
		}
	}
	seen := map[string]bool{TokenScopeRead: true}
	for _, s := range in {
		switch s {
		case TokenScopeRead, TokenScopeAct, TokenScopeConfig, TokenScopeSSH:
			seen[s] = true
		default:
			return nil, fmt.Errorf("unknown token scope %q", s)
		}
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out, nil
}

// SSHOnly reports whether scopes are exactly the ssh scope: such a token
// authenticates on the SSH tunnel endpoint and nowhere else.
func SSHOnly(scopes []string) bool {
	return len(scopes) == 1 && scopes[0] == TokenScopeSSH
}

func hashToken(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

func randomTokenID() (string, error) {
	// base64url's alphabet includes '-', so a random ID could in principle begin
	// with BootstrapTokenIDPrefix and then be mistaken for an environment-declared
	// token by DeleteToken. Astronomically unlikely, but the fix is one retry, and
	// "unlikely" is a poor foundation for a check that decides whether a
	// credential can be revoked.
	for {
		b := make([]byte, 9)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		id := base64.RawURLEncoding.EncodeToString(b)
		if !strings.HasPrefix(id, BootstrapTokenIDPrefix) {
			return id, nil
		}
	}
}
