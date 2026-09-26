package store

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Bootstrap tokens: API tokens declared in the daemon's environment instead of
// minted through POST /api/v1/tokens (issue #1386).
//
// Why they exist. Minting requires either a browser session or a token that
// already exists, and sessions come only from a WebAuthn ceremony — so the
// first token of any deployment is a manual ceremony, and because minting is
// session-gated there is no way to build a rotator. That makes every unattended
// consumer (a codeN seat on tc, a cron job, an operator's laptop) impossible to
// provision declaratively.
//
// A bootstrap token closes that: the deployment declares
// `name:scopes:sha256hex` in AGENTLOOP_BOOTSTRAP_TOKENS and the plaintext is
// delivered to the consumer by whatever already delivers its other secrets. Both
// halves are then config, so provisioning and rotation are a commit rather than
// a human at a browser.
//
// Only the HASH is declared. The daemon's environment therefore holds nothing a
// thief could present as a credential — strictly better than RUNSTORE_TOKEN
// (internal/runstore/auth.go), the existing static-shared-token precedent in
// this codebase, which carries its plaintext in a Secret.
//
// What they deliberately are NOT:
//
//   - not revocable through the API. They have no file to delete, so
//     DELETE /api/v1/tokens/{id} refuses them with ErrBootstrapTokenImmutable
//     rather than appearing to succeed. Revoking one means removing it from the
//     environment, which needs a daemon restart — the env is read once at
//     startup. Prefer a short-lived minted token wherever a fast revoke matters.
//   - not expiring. There is no expiry field: an expiry that outlived its
//     declaration would be indistinguishable from a typo, and rotation here is
//     the deployment's job, not the token's.
//
// Two limits of a hash-only declaration, neither fixable here. The daemon cannot
// verify the plaintext carries the `agl_` prefix or any particular entropy — it
// only ever sees the digest — so a weak declared secret is the operator's
// responsibility. And because the declaration is consulted BEFORE the on-disk
// store, declaring the digest of a plaintext that is also a minted token shadows
// that token: the declaration's scopes and username win, and revoking the minted
// token no longer stops the plaintext working. That requires deliberately hashing
// a live plaintext, so it is a footgun rather than an attack, but it is real.
//
// They ARE listed by ListTokens, so the token list stays an honest inventory of
// everything that can authenticate. LastUsedAt is tracked for them too — it is
// the only detection surface an operator has for a credential like this — but in
// memory only, since there is no file to flush it to, so it resets when the
// daemon restarts. An empty LastUsedAt therefore means "not used since this
// process started", not "never used".

// BootstrapTokenIDPrefix marks the synthetic ID of a bootstrap token, so an
// operator reading a token list or an audit log can tell at a glance that the
// credential came from the environment and cannot be revoked through the API.
// randomTokenID never produces an ID with this prefix, so the two ID spaces
// cannot collide.
const BootstrapTokenIDPrefix = "bootstrap-"

// ErrBootstrapTokenImmutable is returned by DeleteToken for a bootstrap token.
// Callers should surface it as a 409, not a 404: the token exists and
// authenticates, it simply is not this API's to remove.
var ErrBootstrapTokenImmutable = errors.New(
	"token is declared in the daemon's environment (AGENTLOOP_BOOTSTRAP_TOKENS) " +
		"and cannot be revoked through the API; remove it there and restart the daemon")

// bootstrapNamePattern restricts a bootstrap token's name. Stricter than
// tokenNamePattern, which permits spaces: the name is both a field in a
// whitespace-separated env value and the suffix of the synthetic token ID, so it
// must contain neither whitespace nor a path separator.
var bootstrapNamePattern = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,64}$`)

// bootstrapHashPattern matches a hex-encoded SHA-256 digest, the same encoding
// Token.Hash uses on disk.
var bootstrapHashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// sha256OfEmpty is hex(sha256("")), rejected as a declared hash — see the guard
// in ParseBootstrapTokens.
const sha256OfEmpty = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// ErrBootstrapTokenImpersonates is returned when a declaration names a username
// that belongs to a real, passkey-registered operator.
//
// This matters more than it looks. A request's forge credential is resolved
// purely from the principal's username (apiv1_actions.go forgeClientFor ->
// GetForgeIdentity -> DecryptToken), and the loop's action allowlist is checked
// against that identity's forge login. Before bootstrap tokens, a token's
// Username was always a principal who had completed a WebAuthn ceremony;
// declaring one in an env var breaks that binding. Left unchecked, whoever holds
// a declared plaintext — an unattended agent seat, by design — could act with a
// named human's decrypted forge PAT, post as them, and overwrite or disconnect
// their forge identity, without their knowledge or consent.
//
// So a declared username must not be an existing user. Enforced twice: at
// startup by ValidateBootstrapTokens (loud, fails the daemon) and again at
// authentication time (fails closed) for a user registered after startup.
var ErrBootstrapTokenImpersonates = errors.New(
	"bootstrap token declares a username belonging to a registered operator; " +
		"pick a name no passkey user has, so the credential cannot assume a human's forge identity")

// BootstrapToken is one declared token: a name, the scopes it carries, the
// SHA-256 of its plaintext, and the username it authenticates as.
type BootstrapToken struct {
	// Name labels the token in listings and forms its synthetic ID.
	Name string

	// Username is the principal the token authenticates as. It drives forge
	// attribution and the action allowlist, so it is worth setting explicitly on
	// any token that will touch those endpoints; it defaults to Name.
	Username string

	// Scopes is the normalised scope set — always contains "read".
	Scopes []string

	// Hash is the lowercase hex SHA-256 of the plaintext bearer string, as the
	// client will send it. The plaintext never appears here — which also means
	// nothing here can check that it carries the "agl_" prefix or any minimum
	// entropy; only the operator generating it can.
	Hash string
}

// ID returns the synthetic token ID this declaration surfaces as.
func (b BootstrapToken) ID() string { return BootstrapTokenIDPrefix + b.Name }

// ParseBootstrapTokens parses the AGENTLOOP_BOOTSTRAP_TOKENS value into
// declarations. An empty or all-whitespace value yields (nil, nil) — bootstrap
// tokens are opt-in.
//
// Each entry is `name:scopes:sha256hex` or `name:scopes:sha256hex:username`,
// where scopes are joined with "+". Entries are separated by whitespace
// (newlines included, so a multi-line Secret value works) or commas:
//
//	codeN-seats:read+act:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08
//
// The digest is over the plaintext exactly as the client will send it, with no
// trailing newline:
//
//	printf %s "$TOKEN" | sha256sum
//
// Malformed input is always an error rather than a skipped entry: a typo that
// silently dropped a credential would surface as an unexplained 401 long after
// the deploy that caused it.
func ParseBootstrapTokens(raw string) ([]BootstrapToken, error) {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	if len(fields) == 0 {
		return nil, nil
	}
	out := make([]BootstrapToken, 0, len(fields))
	seenName := make(map[string]bool, len(fields))
	seenHash := make(map[string]bool, len(fields))
	for _, entry := range fields {
		parts := strings.Split(entry, ":")
		if len(parts) < 3 || len(parts) > 4 {
			return nil, fmt.Errorf(
				"entry %q: want name:scopes:sha256hex[:username], got %d colon-separated fields",
				entry, len(parts))
		}
		name, rawScopes, hash := parts[0], parts[1], strings.ToLower(parts[2])
		if !bootstrapNamePattern.MatchString(name) {
			return nil, fmt.Errorf("entry %q: name %q must match %s", entry, name, bootstrapNamePattern)
		}
		if !bootstrapHashPattern.MatchString(hash) {
			return nil, fmt.Errorf(
				"entry %q: hash must be a hex SHA-256 digest of the plaintext (printf %%s \"$TOKEN\" | sha256sum)",
				entry)
		}
		// The digest of the empty string is what the documented recipe emits when
		// $TOKEN is unset -- the single most likely mistake in this workflow. It
		// parses as valid hex and would start the daemon happily with a credential
		// that can never authenticate, which is exactly the silent failure this
		// parser exists to prevent.
		if hash == sha256OfEmpty {
			return nil, fmt.Errorf(
				"entry %q: hash is the digest of the EMPTY string -- $TOKEN was probably unset when "+
					"the digest was generated; no bearer string can ever match it", entry)
		}
		// normaliseScopes rejects unknown scopes and always adds "read", so a
		// typo cannot silently widen or narrow what the token carries.
		scopes, err := normaliseScopes(strings.Split(rawScopes, "+"))
		if err != nil {
			return nil, fmt.Errorf("entry %q: %w", entry, err)
		}
		username := name
		if len(parts) == 4 && parts[3] != "" {
			username = parts[3]
		}
		if err := ValidateUsername(username); err != nil {
			return nil, fmt.Errorf("entry %q: %w", entry, err)
		}
		if seenName[name] {
			return nil, fmt.Errorf("entry %q: duplicate name %q", entry, name)
		}
		// Two names sharing one plaintext makes the listing lie about which
		// credential is in use, and LookupToken would resolve it to whichever
		// entry came first.
		if seenHash[hash] {
			return nil, fmt.Errorf("entry %q: duplicate hash (two names declare the same plaintext)", entry)
		}
		seenName[name] = true
		seenHash[hash] = true
		out = append(out, BootstrapToken{Name: name, Username: username, Scopes: scopes, Hash: hash})
	}
	return out, nil
}

// token renders the declaration as the Token record the auth path and the
// listings expect. declaredAt stands in for CreatedAt: a bootstrap token has no
// creation event, and "present since this process started" is the true and
// useful thing to show an operator.
func (b BootstrapToken) token(declaredAt time.Time) *Token {
	return &Token{
		ID:        b.ID(),
		Hash:      b.Hash,
		Username:  b.Username,
		Name:      b.Name,
		Scopes:    append([]string(nil), b.Scopes...),
		CreatedAt: declaredAt,
	}
}

// lookupBootstrapLocked returns the bootstrap token whose hash matches, or nil.
// Unlike the on-disk path there is no file to touch and no cache to populate:
// the slice is tiny, held in memory, and fixed for the life of the process. The
// only state it records is LastUsedAt, in memory, for the listing.
// Must be called with s.mu held.
func (s *Store) lookupBootstrapLocked(wantHash string, now time.Time) *Token {
	for _, b := range s.bootstrap {
		if subtle.ConstantTimeCompare([]byte(b.Hash), []byte(wantHash)) == 1 {
			// Re-check the impersonation guard on every authentication, not just
			// at startup: a passkey user matching this declared username may have
			// been approved since. Fail closed -- refusing a machine credential
			// is recoverable, handing it a human's forge PAT is not.
			if ok, err := s.userExistsLocked(b.Username); err != nil || ok {
				return nil
			}
			s.bootstrapLastUsed[b.Name] = now
			t := b.token(s.bootstrapAt)
			t.LastUsedAt = now
			return t
		}
	}
	return nil
}

// isDeclaredBootstrapID reports whether id names an actually-declared bootstrap
// token. Takes s.mu itself, so it must NOT be called from under the lock.
func (s *Store) isDeclaredBootstrapID(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range s.bootstrap {
		if b.ID() == id {
			return true
		}
	}
	return false
}

// ValidateBootstrapTokens reports whether every declaration is safe to serve.
// Call it once at startup, after New, and treat an error as fatal: a declaration
// that names a registered operator would let the credential act as them.
func (s *Store) ValidateBootstrapTokens() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range s.bootstrap {
		ok, err := s.userExistsLocked(b.Username)
		if err != nil {
			return fmt.Errorf("bootstrap token %q: checking username %q: %w", b.Name, b.Username, err)
		}
		if ok {
			return fmt.Errorf("bootstrap token %q declares username %q: %w",
				b.Name, b.Username, ErrBootstrapTokenImpersonates)
		}
	}
	return nil
}

// bootstrapTokensLocked renders every declaration as a Token for ListTokens,
// carrying whatever LastUsedAt this process has observed.
// Must be called with s.mu held.
func (s *Store) bootstrapTokensLocked() []*Token {
	out := make([]*Token, 0, len(s.bootstrap))
	for _, b := range s.bootstrap {
		t := b.token(s.bootstrapAt)
		if used, ok := s.bootstrapLastUsed[b.Name]; ok {
			t.LastUsedAt = used
		}
		out = append(out, t)
	}
	return out
}
