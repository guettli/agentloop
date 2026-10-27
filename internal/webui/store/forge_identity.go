package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Forge provider identifiers. These name the API dialect a stored PAT speaks,
// not the concrete host — Codeberg, a self-hosted Gitea and Forgejo all share
// the "gitea" dialect, so they collapse to one provider value.
const (
	// ForgeProviderGitHub is github.com and GitHub Enterprise.
	ForgeProviderGitHub = "github"
	// ForgeProviderGitea is Gitea, Forgejo and Codeberg.
	ForgeProviderGitea = "gitea"
	// ForgeProviderGitLab is gitlab.com and self-hosted GitLab.
	ForgeProviderGitLab = "gitlab"
)

// EncryptionKeyBytes is the required length of the AES-GCM key the daemon feeds
// in via AGENTLOOP_TOKEN_ENC_KEY (AES-256).
const EncryptionKeyBytes = 32

// ForgeIdentity binds an agentloop user (Layer A — the passkey session) to a
// forge identity (Layer B — a Personal Access Token). The plaintext PAT is
// never persisted: TokenEnc holds it AES-GCM-sealed under the daemon-wide
// AGENTLOOP_TOKEN_ENC_KEY. Rotating that key invalidates every stored identity
// (decryption fails), and users reconnect.
//
// Keyed on disk by the agentloop Username so a user has exactly one connected
// forge identity at a time; connecting again overwrites it.
type ForgeIdentity struct {
	// Username is the agentloop (passkey) login this identity belongs to. It
	// names the on-disk file.
	Username string `json:"username"`

	// Provider is the forge dialect: one of ForgeProvider*.
	Provider string `json:"provider"`

	// Domain is the forge host the PAT authenticates against (e.g.
	// "github.com", "codeberg.org"). Mutations targeting a loop on a different
	// host are refused.
	Domain string `json:"domain"`

	// Login is the forge username the PAT resolved to when it was verified
	// against the forge's current-user endpoint. This — not the agentloop
	// Username — is what authorization is checked against (it must appear in
	// the target loop's Config.Usernames).
	Login string `json:"login"`

	// TokenEnc is the AES-GCM-sealed PAT, base64 (std) encoded as
	// base64(nonce || ciphertext || tag). Never logged, never returned by the
	// API.
	TokenEnc string `json:"tokenEnc"`

	// Scopes is the set of OAuth scopes the forge reported for the PAT at
	// verification time (best effort — empty when the forge does not expose
	// them). Surfaced read-only so a user can sanity-check they granted enough.
	Scopes []string `json:"scopes,omitempty"`

	// AddedAt is when the identity was first connected.
	AddedAt time.Time `json:"addedAt"`

	// LastUsedAt is updated when the identity is used to drive a forge
	// mutation. Zero until first use.
	LastUsedAt time.Time `json:"lastUsedAt,omitempty"`

	// LastVerifiedAt is the last time the PAT was confirmed live against the
	// forge's current-user endpoint. Drives the 24h re-ping in the SPA.
	LastVerifiedAt time.Time `json:"lastVerifiedAt,omitempty"`

	// ExpiresAt is the PAT's expiry as the forge reported it at the last
	// verification. Zero when the forge does not report one.
	ExpiresAt time.Time `json:"expiresAt,omitempty"`

	// RejectedAt is when the forge last answered 401 for this PAT, either on a
	// re-verification or on a mutation. Zero while the PAT is accepted; a
	// successful re-verification or reconnect clears it. Drives the personal
	// half of the forge-token banner.
	RejectedAt time.Time `json:"rejectedAt,omitempty"`
}

// ParseEncryptionKey decodes a base64 (std) encoded AES-256 key and validates
// its length. Empty input returns a nil key and no error so the daemon can run
// without forge identities configured — callers treat a nil key as "forge
// connect disabled".
func ParseEncryptionKey(b64 string) ([]byte, error) {
	if b64 == "" {
		return nil, nil
	}
	key, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("decode encryption key: %w", err)
	}
	if len(key) != EncryptionKeyBytes {
		return nil, fmt.Errorf("encryption key must be %d bytes (got %d); generate one with `openssl rand -base64 32`", EncryptionKeyBytes, len(key))
	}
	return key, nil
}

// EncryptToken seals plaintext with AES-GCM under key and returns
// base64(nonce || ciphertext). key must be EncryptionKeyBytes long.
func EncryptToken(key []byte, plaintext string) (string, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return base64.StdEncoding.EncodeToString(sealed), nil
}

// DecryptToken reverses EncryptToken. It returns an error when key is wrong
// (including after a key rotation), when the blob is malformed, or when the
// GCM tag does not authenticate.
func DecryptToken(key []byte, enc string) (string, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return "", err
	}
	sealed, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return "", fmt.Errorf("decode sealed token: %w", err)
	}
	ns := gcm.NonceSize()
	if len(sealed) < ns {
		return "", errors.New("sealed token too short")
	}
	nonce, ciphertext := sealed[:ns], sealed[ns:]
	plaintext, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", fmt.Errorf("decrypt token (wrong key or corrupt data): %w", err)
	}
	return string(plaintext), nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != EncryptionKeyBytes {
		return nil, fmt.Errorf("encryption key must be %d bytes (got %d)", EncryptionKeyBytes, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (s *Store) forgeIdentityPath(username string) string {
	return filepath.Join(s.dir, "forge", username+".json")
}

// GetForgeIdentity returns the forge identity connected by username, or
// (nil, false) when none is connected.
func (s *Store) GetForgeIdentity(username string) (*ForgeIdentity, bool, error) {
	if err := ValidateUsername(username); err != nil {
		return nil, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var fi ForgeIdentity
	ok, err := readJSON(s.forgeIdentityPath(username), &fi)
	if err != nil || !ok {
		return nil, ok, err
	}
	return &fi, true, nil
}

// PutForgeIdentity writes (or overwrites) a forge identity. The PAT in
// TokenEnc must already be sealed by the caller (EncryptToken).
func (s *Store) PutForgeIdentity(fi *ForgeIdentity) error {
	if err := ValidateUsername(fi.Username); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return writeJSON(s.forgeIdentityPath(fi.Username), fi)
}

// UpdateForgeIdentity applies fn to username's stored identity and writes it
// back, all under the store lock, so concurrent writers (the status poll's
// re-verify, an action recording a 401, a reconnect) cannot clobber each
// other with a stale snapshot. tokenEnc is the sealed PAT the caller observed:
// when the stored identity was replaced (reconnect) or removed (disconnect)
// in the meantime, the update is skipped and updated is false.
func (s *Store) UpdateForgeIdentity(username, tokenEnc string, fn func(*ForgeIdentity)) (updated bool, err error) {
	if err := ValidateUsername(username); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path := s.forgeIdentityPath(username)
	var fi ForgeIdentity
	ok, err := readJSON(path, &fi)
	if err != nil {
		return false, err
	}
	if !ok || fi.TokenEnc != tokenEnc {
		return false, nil
	}
	fn(&fi)
	return true, writeJSON(path, &fi)
}

// DeleteForgeIdentity removes the forge identity for username. A missing
// identity is not an error — disconnecting an absent identity is a no-op.
func (s *Store) DeleteForgeIdentity(username string) error {
	if err := ValidateUsername(username); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := os.Remove(s.forgeIdentityPath(username))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// ListForgeIdentities returns every connected forge identity, sorted by
// username. Used by operator tooling and tests.
func (s *Store) ListForgeIdentities() ([]*ForgeIdentity, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dir := filepath.Join(s.dir, "forge")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []*ForgeIdentity
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		var fi ForgeIdentity
		ok, err := readJSON(filepath.Join(dir, e.Name()), &fi)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		out = append(out, &fi)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Username < out[j].Username })
	return out, nil
}
