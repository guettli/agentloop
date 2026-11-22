// Package store persists Web UI authentication state on disk.
//
// Layout under <dir> (typically repo-data/webui/):
//
//	users/<username>.json     — approved user with WebAuthn credentials
//	pending/<username>.json   — registration awaiting operator approval
//	transient/<sid>.json      — short-lived WebAuthn challenge sessions
//	sessions/<token>.json     — authenticated browser sessions
//
// One file per record keeps each write atomic and makes the on-disk state
// trivially inspectable. Concurrent access is serialized with a process-wide
// mutex: the Web UI is a single binary, so per-file locking would only add
// noise.
package store

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
)

// usernamePattern restricts usernames to a small, filesystem-safe alphabet so
// that `<username>.json` is always a valid file name on every platform.
var usernamePattern = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,64}$`)

// User is a registered (approved) Web UI user.
//
// It implements webauthn.User so the go-webauthn package can use it directly.
type User struct {
	// ID is the opaque user handle (random, 32 bytes). Stable across logins.
	ID []byte `json:"id"`

	// Name is the human-typed login name. Kept lowercase for case-insensitive
	// lookup; the on-disk filename derives from it.
	Name string `json:"name"`

	// DisplayName is what the operator sees in the CLI and what the browser
	// shows in the platform's passkey picker.
	DisplayName string `json:"displayName"`

	// Credentials is the set of registered passkeys for this user.
	Credentials []webauthn.Credential `json:"credentials"`

	// CreatedAt is the time the user was approved.
	CreatedAt time.Time `json:"createdAt"`
}

// WebAuthnID implements webauthn.User.
func (u *User) WebAuthnID() []byte { return u.ID }

// WebAuthnName implements webauthn.User.
func (u *User) WebAuthnName() string { return u.Name }

// WebAuthnDisplayName implements webauthn.User.
func (u *User) WebAuthnDisplayName() string { return u.DisplayName }

// WebAuthnCredentials implements webauthn.User.
func (u *User) WebAuthnCredentials() []webauthn.Credential { return u.Credentials }

// Pending is a registration that completed in the browser but is waiting for
// the operator to approve it via the agentloop CLI.
type Pending struct {
	User      User      `json:"user"`
	CreatedAt time.Time `json:"createdAt"`
	// RemoteAddr records the client IP that completed the WebAuthn ceremony.
	// Surfaced in the CLI so the operator can sanity-check who is asking.
	RemoteAddr string `json:"remoteAddr"`
}

// Session is an authenticated browser session.
type Session struct {
	Token     string    `json:"token"`
	Username  string    `json:"username"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// Transient is a short-lived WebAuthn challenge session (the server side of
// one in-flight registration or login ceremony).
type Transient struct {
	ID        string               `json:"id"`
	Session   webauthn.SessionData `json:"session"`
	Username  string               `json:"username"`
	ExpiresAt time.Time            `json:"expiresAt"`
}

// authCacheTTL bounds how long a positive session or token lookup is served
// from memory before it is re-read from disk. Kept short so an out-of-band edit
// to the on-disk state (rare — the Web UI is a single binary) is picked up
// quickly; in-process revocations evict the cache immediately regardless.
const authCacheTTL = 30 * time.Second

// lastUsedThrottle bounds how often a token's LastUsedAt is flushed to disk. On
// a busy API path the same token authenticates many times per second; without
// throttling every request would rewrite the token file. LastUsedAt is only an
// operator convenience, so a few minutes of staleness is acceptable.
const lastUsedThrottle = 5 * time.Minute

// sessionCacheEntry is a positive GetSession result held in memory until
// cachedAt+authCacheTTL. Expiry is always re-checked against the caller's now,
// so a cached-but-since-expired session is still rejected.
type sessionCacheEntry struct {
	sess     Session
	cachedAt time.Time
}

// tokenCacheEntry is a positive LookupToken result, keyed by the token hash.
type tokenCacheEntry struct {
	token    Token
	cachedAt time.Time
}

// Store is the persistent state for the Web UI (users, passkeys, sessions,
// tokens, SSH keys, forge identities), kept in a Backend.
type Store struct {
	// dir is the root of the directory backend (New); empty for any other.
	dir string
	b   Backend
	mu  sync.Mutex

	// sessionCache maps a session token to its last positive lookup; tokenCache
	// maps a token hash to its last positive lookup. Both avoid a disk read on
	// the hot /api/v1 auth path. Guarded by mu.
	sessionCache map[string]sessionCacheEntry
	tokenCache   map[string]tokenCacheEntry

	// lastUsedWrite maps a token ID to the wall-clock time its LastUsedAt was
	// last flushed to disk, so writes can be throttled to lastUsedThrottle.
	// Guarded by mu.
	lastUsedWrite map[string]time.Time

	// bootstrap holds the tokens declared in the daemon's environment (see
	// bootstraptoken.go). bootstrapAt stands in for their CreatedAt. Guarded by
	// mu, like bootstrapLastUsed: with a declaration FILE the set is re-read as
	// it changes, so it is no longer fixed at construction.
	bootstrap         []BootstrapToken
	bootstrapAt       time.Time
	bootstrapLastUsed map[string]time.Time

	// bootstrapFile, when set, is a file whose contents are the declaration —
	// re-read on a bounded interval so a rotation or a revocation takes effect
	// without restarting the daemon. bootstrapReadAt is when it was last read.
	// Mutually exclusive with an inline declaration; see WithBootstrapTokenFile.
	bootstrapFile   string
	bootstrapReadAt time.Time
	// bootstrapRetryAfter is how long the current cached result is good for:
	// bootstrapFileTTL after a successful read, bootstrapRetryInterval after a
	// failed one. bootstrapLoggedAt rate-limits the problem log.
	bootstrapRetryAfter time.Duration
	bootstrapLoggedAt   time.Time

	// nowFn is the store's OWN clock, used only for the declaration-file TTL.
	//
	// It exists because that TTL compares a stored timestamp against "now", and
	// the callers of the readers do not share one notion of now: LookupToken is
	// handed the server's clock, while ListTokens and GetToken take none. Writing
	// the same field from two domains pins it — once the domain that is ahead
	// stamps it, the other's subtraction is permanently negative and that reader
	// never refreshes again, so a revoked token authenticates forever. Keeping the
	// TTL on one clock removes the class rather than the instance.
	nowFn func() time.Time
}

// Option configures a Store at construction.
type Option func(*Store)

// WithBootstrapTokens installs tokens declared in the daemon's environment.
// declaredAt is reported as their CreatedAt — a bootstrap token has no creation
// event, so the caller passes the time it observed the declaration (process
// start), which keeps the clock injectable for tests.
func WithBootstrapTokens(declaredAt time.Time, tokens []BootstrapToken) Option {
	return func(s *Store) {
		s.bootstrap = tokens
		s.bootstrapAt = declaredAt
	}
}

// WithBootstrapTokenFile installs a FILE whose contents declare bootstrap tokens,
// in the same format as the inline value. The file is re-read at most once per
// bootstrapFileTTL, so editing it rotates or revokes the credential without a
// daemon restart — which an inline declaration cannot do, because environment
// variables are injected once at container start and Kubernetes never updates
// them in a running container.
//
// declaredAt is reported as CreatedAt for tokens read from it, as with the
// inline form.
func WithBootstrapTokenFile(declaredAt time.Time, path string) Option {
	return func(s *Store) {
		s.bootstrapFile = path
		s.bootstrapAt = declaredAt
	}
}

// New returns a Store on the directory layout rooted at dir (one JSON file
// per record, sub-directories created on demand). The daemon uses
// NewWithBackend with the config DB instead; New remains for tests and for
// reading a not-yet-migrated directory.
func New(dir string, opts ...Option) *Store {
	s := NewWithBackend(dirBackend{dir: dir}, opts...)
	s.dir = dir
	return s
}

// NewWithBackend returns a Store that keeps its records in b.
func NewWithBackend(b Backend, opts ...Option) *Store {
	s := &Store{
		b:                 b,
		sessionCache:      make(map[string]sessionCacheEntry),
		tokenCache:        make(map[string]tokenCacheEntry),
		lastUsedWrite:     make(map[string]time.Time),
		bootstrapLastUsed: make(map[string]time.Time),
		nowFn:             time.Now,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Dir returns the directory of a directory-backed store (New), or "" for any
// other backend.
func (s *Store) Dir() string { return s.dir }

// Ping reports whether the backend is usable, for the readiness probe.
func (s *Store) Ping() error { return s.b.Ping() }

// ValidateUsername returns nil iff name is a syntactically valid username.
func ValidateUsername(name string) error {
	if !usernamePattern.MatchString(name) {
		return fmt.Errorf("username %q must match %s", name, usernamePattern)
	}
	return nil
}

// GetUser returns the approved user with this name, or (nil, false) if no such
// user exists.
func (s *Store) GetUser(name string) (*User, bool, error) {
	if err := ValidateUsername(name); err != nil {
		return nil, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var u User
	ok, err := s.getJSON(kindUsers, name, &u)
	if err != nil || !ok {
		return nil, ok, err
	}
	return &u, true, nil
}

// userExistsLocked reports whether an approved user with this name exists. The
// unlocked twin of GetUser, for callers that already hold s.mu (the bootstrap
// impersonation guard) — GetUser locks, so calling it from under the lock would
// deadlock. Must be called with s.mu held.
func (s *Store) userExistsLocked(name string) (bool, error) {
	if err := ValidateUsername(name); err != nil {
		return false, err
	}
	_, ok, err := s.b.Get(kindUsers, name)
	return ok, err
}

// GetUserByHandle returns the approved user whose ID equals handle.
//
// This is used by the WebAuthn discoverable-login flow: the browser sends back
// only the user handle, not the username, and the server must locate the user.
func (s *Store) GetUserByHandle(handle []byte) (*User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	objs, err := s.b.List(kindUsers)
	if err != nil {
		return nil, err
	}
	for _, o := range objs {
		var u User
		if err := json.Unmarshal(o.Data, &u); err != nil {
			continue
		}
		if bytesEqual(u.ID, handle) {
			return &u, nil
		}
	}
	return nil, fs.ErrNotExist
}

// SaveUser writes (or overwrites) an approved user.
func (s *Store) SaveUser(u *User) error {
	if err := ValidateUsername(u.Name); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.putJSON(kindUsers, u.Name, u)
}

// DeleteUser removes an approved user. Returns fs.ErrNotExist if there was none.
func (s *Store) DeleteUser(name string) error {
	if err := ValidateUsername(name); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	existed, err := s.b.Delete(kindUsers, name)
	if err != nil {
		return err
	}
	if !existed {
		return fs.ErrNotExist
	}
	return nil
}

// ListUsers returns every approved user, sorted by name.
func (s *Store) ListUsers() ([]*User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	objs, err := s.b.List(kindUsers)
	if err != nil {
		return nil, err
	}
	var users []*User
	for _, o := range objs {
		var u User
		if err := json.Unmarshal(o.Data, &u); err != nil {
			return nil, fmt.Errorf("parse %s/%s: %w", kindUsers, o.Key, err)
		}
		users = append(users, &u)
	}
	sort.Slice(users, func(i, j int) bool { return users[i].Name < users[j].Name })
	return users, nil
}

// SavePending writes (or overwrites) a pending registration.
//
// SavePending fails if an approved user with the same name already exists, so
// the CLI cannot accidentally overwrite a working account by approving a new
// passkey under a taken username. Operators delete the existing user first if
// they really mean to re-enroll.
func (s *Store) SavePending(p *Pending) error {
	if err := ValidateUsername(p.User.Name); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok, err := s.b.Get(kindUsers, p.User.Name); err != nil {
		return err
	} else if ok {
		return fmt.Errorf("user %q already exists; delete first to re-enroll", p.User.Name)
	}
	return s.putJSON(kindPending, p.User.Name, p)
}

// GetPending returns the pending registration for name, or (nil, false) if
// none exists.
func (s *Store) GetPending(name string) (*Pending, bool, error) {
	if err := ValidateUsername(name); err != nil {
		return nil, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var p Pending
	ok, err := s.getJSON(kindPending, name, &p)
	if err != nil || !ok {
		return nil, ok, err
	}
	return &p, true, nil
}

// ListPending returns every pending registration, sorted by name.
func (s *Store) ListPending() ([]*Pending, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	objs, err := s.b.List(kindPending)
	if err != nil {
		return nil, err
	}
	var pending []*Pending
	for _, o := range objs {
		var p Pending
		if err := json.Unmarshal(o.Data, &p); err != nil {
			return nil, fmt.Errorf("parse %s/%s: %w", kindPending, o.Key, err)
		}
		pending = append(pending, &p)
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].User.Name < pending[j].User.Name })
	return pending, nil
}

// Approve promotes a pending registration to an approved user. It is a no-op
// if no pending registration exists, returning fs.ErrNotExist.
func (s *Store) Approve(name string) (*User, error) {
	if err := ValidateUsername(name); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var p Pending
	ok, err := s.getJSON(kindPending, name, &p)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fs.ErrNotExist
	}
	if _, exists, err := s.b.Get(kindUsers, name); err != nil {
		return nil, err
	} else if exists {
		return nil, fmt.Errorf("user %q already exists", name)
	}
	user := p.User
	if err := s.putJSON(kindUsers, name, &user); err != nil {
		return nil, err
	}
	if _, err := s.b.Delete(kindPending, name); err != nil {
		return nil, err
	}
	return &user, nil
}

// RejectPending deletes the pending registration for name. Returns
// fs.ErrNotExist if nothing was pending.
func (s *Store) RejectPending(name string) error {
	if err := ValidateUsername(name); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	existed, err := s.b.Delete(kindPending, name)
	if err != nil {
		return err
	}
	if !existed {
		return fs.ErrNotExist
	}
	return nil
}

// NewSession creates an authenticated session for username with the given TTL
// and stores it.
func (s *Store) NewSession(username string, ttl time.Duration, now time.Time) (*Session, error) {
	token, err := randomToken(32)
	if err != nil {
		return nil, err
	}
	sess := &Session{
		Token:     token,
		Username:  username,
		CreatedAt: now,
		ExpiresAt: now.Add(ttl),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Stored under the token's hash and without the plaintext: the record is
	// replicated off-site with the config DB, and a stored bearer value would
	// let anyone who can read the replica replay the session.
	stored := *sess
	stored.Token = ""
	if err := s.putJSON(kindSessions, hashToken(token), &stored); err != nil {
		return nil, err
	}
	return sess, nil
}

// GetSession returns the session for token, or (nil, false) if the session
// does not exist or has expired (in which case the record is removed).
func (s *Store) GetSession(token string, now time.Time) (*Session, bool, error) {
	if token == "" {
		return nil, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.sessionCache[token]; ok && now.Sub(e.cachedAt) < authCacheTTL {
		if now.After(e.sess.ExpiresAt) {
			delete(s.sessionCache, token)
			_, _ = s.b.Delete(kindSessions, hashToken(token))
			return nil, false, nil
		}
		sess := e.sess
		return &sess, true, nil
	}
	var sess Session
	ok, err := s.getJSON(kindSessions, hashToken(token), &sess)
	if err != nil || !ok {
		return nil, ok, err
	}
	sess.Token = token
	if now.After(sess.ExpiresAt) {
		delete(s.sessionCache, token)
		_, _ = s.b.Delete(kindSessions, hashToken(token))
		return nil, false, nil
	}
	s.sessionCache[token] = sessionCacheEntry{sess: sess, cachedAt: now}
	return &sess, true, nil
}

// DeleteSession removes the session for token. A missing session is not an
// error: deleting an already-expired session is the same operation.
func (s *Store) DeleteSession(token string) error {
	if token == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessionCache, token)
	_, err := s.b.Delete(kindSessions, hashToken(token))
	return err
}

// NewTransient creates a short-lived WebAuthn challenge session.
//
// The username field is used by the registration flow to remember which name
// the in-flight ceremony belongs to; login (discoverable) leaves it empty.
func (s *Store) NewTransient(sess webauthn.SessionData, username string, ttl time.Duration, now time.Time) (*Transient, error) {
	id, err := randomToken(32)
	if err != nil {
		return nil, err
	}
	t := &Transient{
		ID:        id,
		Session:   sess,
		Username:  username,
		ExpiresAt: now.Add(ttl),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored := *t
	stored.ID = ""
	if err := s.putJSON(kindTransient, hashToken(id), &stored); err != nil {
		return nil, err
	}
	return t, nil
}

// PopTransient atomically reads and deletes the transient with the given id.
// Returns (nil, false) if it does not exist or has expired.
func (s *Store) PopTransient(id string, now time.Time) (*Transient, bool, error) {
	if id == "" {
		return nil, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var t Transient
	ok, err := s.getJSON(kindTransient, hashToken(id), &t)
	if err != nil || !ok {
		return nil, ok, err
	}
	t.ID = id
	_, _ = s.b.Delete(kindTransient, hashToken(id))
	if now.After(t.ExpiresAt) {
		return nil, false, nil
	}
	return &t, true, nil
}

// CleanupExpired removes sessions and transients past their ExpiresAt.
// Meant to be called occasionally; the Web UI does not rely on it for
// correctness (GetSession/PopTransient also check expiry on read).
func (s *Store) CleanupExpired(now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, kind := range []string{kindSessions, kindTransient} {
		objs, err := s.b.List(kind)
		if err != nil {
			return err
		}
		for _, o := range objs {
			var x struct {
				ExpiresAt time.Time `json:"expiresAt"`
			}
			if err := json.Unmarshal(o.Data, &x); err != nil {
				continue
			}
			if now.After(x.ExpiresAt) {
				_, _ = s.b.Delete(kind, o.Key)
			}
		}
	}
	return nil
}

// NewUserHandle returns a random opaque user handle suitable for User.ID.
func NewUserHandle() ([]byte, error) {
	id := make([]byte, 32)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	return id, nil
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
