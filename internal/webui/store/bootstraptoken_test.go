package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// hashOf is the digest an operator would paste into AGENTLOOP_BOOTSTRAP_TOKENS:
// SHA-256 over the plaintext exactly as the client sends it.
// withClock replaces the store's internal clock, which is used only for the
// bootstrap declaration-file TTL. Test-only on purpose: production always wants
// time.Now, and CI's dead-code gate rejects an exported option no main() reaches.
func withClock(now func() time.Time) Option {
	return func(s *Store) { s.nowFn = now }
}

func hashOf(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

func TestParseBootstrapTokensEmptyIsOptIn(t *testing.T) {
	for _, raw := range []string{"", "   ", "\n\t ", ",,"} {
		got, err := ParseBootstrapTokens(raw)
		if err != nil {
			t.Fatalf("ParseBootstrapTokens(%q) returned error: %v", raw, err)
		}
		if got != nil {
			t.Fatalf("ParseBootstrapTokens(%q) = %v, want nil", raw, got)
		}
	}
}

func TestParseBootstrapTokensAcceptsEntries(t *testing.T) {
	h1, h2 := hashOf("agl_one"), hashOf("agl_two")
	// Mixed separators on purpose: a Secret value may arrive as multiple lines,
	// and an operator may just as reasonably comma-separate them.
	raw := "seats:read+act:" + h1 + ":codeN\n  ci:read:" + h2 + " ,"
	got, err := ParseBootstrapTokens(raw)
	if err != nil {
		t.Fatalf("ParseBootstrapTokens: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d tokens, want 2: %+v", len(got), got)
	}

	if got[0].Name != "seats" {
		t.Errorf("name = %q, want seats", got[0].Name)
	}
	// The optional fourth field decouples the principal from the label; it
	// matters because Username drives forge attribution.
	if got[0].Username != "codeN" {
		t.Errorf("username = %q, want codeN (the explicit 4th field)", got[0].Username)
	}
	if got[0].Hash != h1 {
		t.Errorf("hash = %q, want %q", got[0].Hash, h1)
	}
	if !hasScope(got[0].Scopes, TokenScopeAct) || !hasScope(got[0].Scopes, TokenScopeRead) {
		t.Errorf("scopes = %v, want read+act", got[0].Scopes)
	}
	if got[0].ID() != BootstrapTokenIDPrefix+"seats" {
		t.Errorf("ID() = %q, want %q", got[0].ID(), BootstrapTokenIDPrefix+"seats")
	}

	// Username defaults to the name when the field is omitted.
	if got[1].Username != "ci" {
		t.Errorf("username = %q, want ci (defaulted from name)", got[1].Username)
	}
	// normaliseScopes always adds read, and act must not appear uninvited.
	if hasScope(got[1].Scopes, TokenScopeAct) {
		t.Errorf("scopes = %v, want read only", got[1].Scopes)
	}
}

func TestParseBootstrapTokensUppercaseHashNormalised(t *testing.T) {
	got, err := ParseBootstrapTokens("a:read:" + strings.ToUpper(hashOf("agl_x")))
	if err != nil {
		t.Fatalf("ParseBootstrapTokens: %v", err)
	}
	if got[0].Hash != hashOf("agl_x") {
		t.Errorf("hash not lowercased: %q", got[0].Hash)
	}
}

// A malformed declaration must fail startup rather than be skipped: a silently
// dropped entry surfaces much later as an unexplained 401.
func TestParseBootstrapTokensRejectsMalformed(t *testing.T) {
	good := hashOf("agl_ok")
	cases := map[string]string{
		"too few fields":    "name:read",
		"too many fields":   "name:read:" + good + ":user:extra",
		"short hash":        "name:read:abc123",
		"non-hex hash":      "name:read:" + strings.Repeat("z", 64),
		"empty hash":        "name:read:",
		"unknown scope":     "name:admin:" + good,
		"empty scope field": "name::" + good,
		"name with slash":   "a/b:read:" + good,
		"empty name":        ":read:" + good,
		// No whitespace in this one on purpose: entries are whitespace-separated,
		// so "not a username" would split into further entries and the parse
		// would fail on the wrong check.
		"bad username":   "name:read:" + good + ":bad!user",
		"duplicate name": "dup:read:" + good + " dup:read:" + hashOf("agl_other"),
		"duplicate hash": "one:read:" + good + " two:read:" + good,
	}
	for label, raw := range cases {
		if _, err := ParseBootstrapTokens(raw); err == nil {
			t.Errorf("%s: ParseBootstrapTokens(%q) succeeded, want error", label, raw)
		}
	}
}

func TestBootstrapTokenAuthenticatesWithoutTouchingDisk(t *testing.T) {
	dir := t.TempDir()
	declared := time.Date(2026, 9, 25, 8, 0, 0, 0, time.UTC)
	plaintext := "agl_bootstrap_secret"
	tokens, err := ParseBootstrapTokens("seats:read+act:" + hashOf(plaintext) + ":codeN")
	if err != nil {
		t.Fatalf("ParseBootstrapTokens: %v", err)
	}
	s := New(dir, WithBootstrapTokens(declared, tokens))

	now := declared.Add(time.Hour)
	got, ok, err := s.LookupToken(plaintext, now)
	if err != nil || !ok {
		t.Fatalf("LookupToken = (%v, %v, %v), want a token", got, ok, err)
	}
	if got.Username != "codeN" {
		t.Errorf("Username = %q, want codeN", got.Username)
	}
	if !got.HasScope(TokenScopeAct) {
		t.Errorf("scopes = %v, want act", got.Scopes)
	}
	if !got.CreatedAt.Equal(declared) {
		t.Errorf("CreatedAt = %v, want the declaration time %v", got.CreatedAt, declared)
	}
	// No expiry field exists for a bootstrap token, so it must not appear to
	// have one — an expiry nobody set would be a confusing way to fail.
	if !got.ExpiresAt.IsZero() {
		t.Errorf("ExpiresAt = %v, want zero", got.ExpiresAt)
	}
	// The whole point of declaring only a hash is that nothing lands on disk:
	// the store dir must still be untouched.
	if _, statErr := os.Stat(filepath.Join(dir, "tokens")); !os.IsNotExist(statErr) {
		t.Errorf("tokens dir exists after a bootstrap lookup (stat err = %v)", statErr)
	}

	// A near-miss plaintext must not authenticate.
	if _, ok, _ := s.LookupToken(plaintext+"x", now); ok {
		t.Error("a wrong plaintext authenticated")
	}
	if _, ok, _ := s.LookupToken("", now); ok {
		t.Error("the empty plaintext authenticated")
	}
}

func TestBootstrapTokenListedWithLastUsed(t *testing.T) {
	declared := time.Date(2026, 9, 25, 8, 0, 0, 0, time.UTC)
	plaintext := "agl_listed"
	tokens, err := ParseBootstrapTokens("seats:read:" + hashOf(plaintext))
	if err != nil {
		t.Fatalf("ParseBootstrapTokens: %v", err)
	}
	s := New(t.TempDir(), WithBootstrapTokens(declared, tokens))

	// Listed before ever being used, so the inventory is complete from startup.
	list, err := s.ListTokens()
	if err != nil {
		t.Fatalf("ListTokens: %v", err)
	}
	if len(list) != 1 || list[0].ID != BootstrapTokenIDPrefix+"seats" {
		t.Fatalf("ListTokens = %+v, want one bootstrap token", list)
	}
	if !list[0].LastUsedAt.IsZero() {
		t.Errorf("LastUsedAt = %v before first use, want zero", list[0].LastUsedAt)
	}

	used := declared.Add(2 * time.Hour)
	if _, ok, _ := s.LookupToken(plaintext, used); !ok {
		t.Fatal("bootstrap token did not authenticate")
	}
	list, err = s.ListTokens()
	if err != nil {
		t.Fatalf("ListTokens: %v", err)
	}
	// LastUsedAt is the only detection surface for a credential that cannot be
	// revoked through the API, so it has to be observable in the listing.
	if !list[0].LastUsedAt.Equal(used) {
		t.Errorf("LastUsedAt = %v, want %v", list[0].LastUsedAt, used)
	}
}

func TestListTokensIncludesBothSources(t *testing.T) {
	declared := time.Date(2026, 9, 25, 8, 0, 0, 0, time.UTC)
	tokens, err := ParseBootstrapTokens("seats:read:" + hashOf("agl_env"))
	if err != nil {
		t.Fatalf("ParseBootstrapTokens: %v", err)
	}
	s := New(t.TempDir(), WithBootstrapTokens(declared, tokens))
	if _, _, err := s.NewToken("alice", "laptop", []string{TokenScopeRead}, time.Time{}, declared.Add(time.Minute)); err != nil {
		t.Fatalf("NewToken: %v", err)
	}
	list, err := s.ListTokens()
	if err != nil {
		t.Fatalf("ListTokens: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("ListTokens returned %d tokens, want 2 (one minted, one declared): %+v", len(list), list)
	}
	var sawBootstrap, sawMinted bool
	for _, tok := range list {
		if strings.HasPrefix(tok.ID, BootstrapTokenIDPrefix) {
			sawBootstrap = true
		} else {
			sawMinted = true
		}
	}
	if !sawBootstrap || !sawMinted {
		t.Errorf("listing missed a source: bootstrap=%v minted=%v", sawBootstrap, sawMinted)
	}
}

func TestDeleteBootstrapTokenRefused(t *testing.T) {
	tokens, err := ParseBootstrapTokens("seats:read:" + hashOf("agl_nodelete"))
	if err != nil {
		t.Fatalf("ParseBootstrapTokens: %v", err)
	}
	s := New(t.TempDir(), WithBootstrapTokens(time.Now(), tokens))

	err = s.DeleteToken(BootstrapTokenIDPrefix + "seats")
	if !errors.Is(err, ErrBootstrapTokenImmutable) {
		t.Fatalf("DeleteToken = %v, want ErrBootstrapTokenImmutable", err)
	}
	// It must still authenticate after the refused delete — the point of the
	// distinct error is that nothing was removed.
	if _, ok, _ := s.LookupToken("agl_nodelete", time.Now()); !ok {
		t.Error("token stopped authenticating after a refused delete")
	}
	// An id that merely LOOKS like a bootstrap token but is declared nowhere must
	// be a plain not-found. Answering "declared in the environment, go remove it
	// and restart" would send the operator after a credential that does not exist.
	if err := s.DeleteToken(BootstrapTokenIDPrefix + "never-declared"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("DeleteToken on an undeclared bootstrap id = %v, want fs.ErrNotExist", err)
	}
}

// A declared username that belongs to a registered operator would let the holder
// of the plaintext act with that human's decrypted forge identity, so it must be
// refused — loudly at startup, and closed at authentication time for a user
// approved after startup.
func TestBootstrapTokenCannotImpersonateRegisteredUser(t *testing.T) {
	dir := t.TempDir()
	plaintext := "agl_impersonator"
	tokens, err := ParseBootstrapTokens("seats:act:" + hashOf(plaintext) + ":alice")
	if err != nil {
		t.Fatalf("ParseBootstrapTokens: %v", err)
	}
	s := New(dir, WithBootstrapTokens(time.Now(), tokens))

	// No such user yet: valid, and it authenticates.
	if err := s.ValidateBootstrapTokens(); err != nil {
		t.Fatalf("ValidateBootstrapTokens with no such user: %v", err)
	}
	if _, ok, _ := s.LookupToken(plaintext, time.Now()); !ok {
		t.Fatal("token did not authenticate before the user existed")
	}

	// Now alice registers a passkey and is approved.
	id, err := NewUserHandle()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveUser(&User{ID: id, Name: "alice", DisplayName: "Alice", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	if err := s.ValidateBootstrapTokens(); !errors.Is(err, ErrBootstrapTokenImpersonates) {
		t.Errorf("ValidateBootstrapTokens = %v, want ErrBootstrapTokenImpersonates", err)
	}
	// Fails closed: the declaration must stop authenticating rather than start
	// resolving alice's forge credential.
	if got, ok, _ := s.LookupToken(plaintext, time.Now()); ok {
		t.Errorf("token still authenticated as %q after that user was registered", got.Username)
	}
}

// sha256("") is what the documented recipe emits when $TOKEN is unset, so it must
// be a startup error rather than a credential that can never match.
func TestParseBootstrapTokensRejectsEmptyStringDigest(t *testing.T) {
	if _, err := ParseBootstrapTokens("a:read:" + hashOf("")); err == nil {
		t.Error("the digest of the empty string was accepted")
	}
}

// Every accessor must agree that a declared token exists.
func TestGetTokenReturnsBootstrapToken(t *testing.T) {
	tokens, err := ParseBootstrapTokens("seats:config:" + hashOf("agl_gettable"))
	if err != nil {
		t.Fatalf("ParseBootstrapTokens: %v", err)
	}
	s := New(t.TempDir(), WithBootstrapTokens(time.Now(), tokens))
	got, ok, err := s.GetToken(BootstrapTokenIDPrefix + "seats")
	if err != nil || !ok {
		t.Fatalf("GetToken = (%v, %v, %v), want the declared token", got, ok, err)
	}
	if !got.HasScope(TokenScopeConfig) {
		t.Errorf("scopes = %v, want config", got.Scopes)
	}
	if _, ok, _ := s.GetToken(BootstrapTokenIDPrefix + "absent"); ok {
		t.Error("GetToken invented an undeclared bootstrap token")
	}
}

// A minted ID that happened to start with the reserved prefix would be
// permanently unrevocable, so randomTokenID must never produce one.
func TestRandomTokenIDNeverUsesBootstrapPrefix(t *testing.T) {
	for range 2000 {
		id, err := randomTokenID()
		if err != nil {
			t.Fatalf("randomTokenID: %v", err)
		}
		if strings.HasPrefix(id, BootstrapTokenIDPrefix) {
			t.Fatalf("randomTokenID produced a reserved id %q", id)
		}
	}
}

// A minted token must keep working unchanged when bootstrap tokens are present:
// the new branch sits in front of the on-disk path, so it must fall through.
func TestMintedTokenStillWorksAlongsideBootstrap(t *testing.T) {
	tokens, err := ParseBootstrapTokens("seats:read:" + hashOf("agl_env"))
	if err != nil {
		t.Fatalf("ParseBootstrapTokens: %v", err)
	}
	now := time.Date(2026, 9, 25, 8, 0, 0, 0, time.UTC)
	s := New(t.TempDir(), WithBootstrapTokens(now, tokens))
	_, plaintext, err := s.NewToken("alice", "laptop", []string{TokenScopeAct}, time.Time{}, now)
	if err != nil {
		t.Fatalf("NewToken: %v", err)
	}
	got, ok, err := s.LookupToken(plaintext, now)
	if err != nil || !ok {
		t.Fatalf("LookupToken = (%v, %v, %v), want the minted token", got, ok, err)
	}
	if got.Username != "alice" {
		t.Errorf("Username = %q, want alice", got.Username)
	}
}

func hasScope(scopes []string, want string) bool {
	for _, s := range scopes {
		if s == want {
			return true
		}
	}
	return false
}

// The whole point of the file form: an edit takes effect without restarting.
func TestBootstrapTokenFilePicksUpChanges(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "decl")
	first := "seats:config:" + hashOf("agl_first")
	if err := os.WriteFile(path, []byte(first), 0o600); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 9, 26, 9, 0, 0, 0, time.UTC)
	clock := t0
	s := New(t.TempDir(), WithBootstrapTokenFile(t0, path), withClock(func() time.Time { return clock }))
	if err := s.ValidateBootstrapTokens(); err != nil {
		t.Fatalf("ValidateBootstrapTokens: %v", err)
	}
	if _, ok, _ := s.LookupToken("agl_first", t0); !ok {
		t.Fatal("the file-declared token did not authenticate")
	}

	// Rotate: new plaintext, same name.
	if err := os.WriteFile(path, []byte("seats:config:"+hashOf("agl_second")), 0o600); err != nil {
		t.Fatal(err)
	}
	// Within the TTL the old set is still served -- bounded staleness, by design.
	clock = t0.Add(bootstrapFileTTL / 2)
	if _, ok, _ := s.LookupToken("agl_second", clock); ok {
		t.Error("the new token authenticated before the TTL elapsed; the re-read is not bounded")
	}
	// After it, the new one works and the old one does not.
	after := t0.Add(bootstrapFileTTL + time.Second)
	clock = after
	if _, ok, _ := s.LookupToken("agl_second", after); !ok {
		t.Error("the rotated token did not authenticate after the TTL")
	}
	clock = after.Add(bootstrapFileTTL + time.Second)
	if _, ok, _ := s.LookupToken("agl_first", clock); ok {
		t.Error("the OLD token still authenticated after rotation -- revocation does not take effect")
	}
}

// Emptying the file is how an operator revokes, so it must take effect quietly.
func TestBootstrapTokenFileEmptiedRevokes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "decl")
	if err := os.WriteFile(path, []byte("seats:config:"+hashOf("agl_revokeme")), 0o600); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 9, 26, 9, 0, 0, 0, time.UTC)
	clock := t0
	s := New(t.TempDir(), WithBootstrapTokenFile(t0, path), withClock(func() time.Time { return clock }))
	if _, ok, _ := s.LookupToken("agl_revokeme", t0); !ok {
		t.Fatal("token did not authenticate to begin with")
	}
	if err := os.WriteFile(path, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	clock = t0.Add(bootstrapFileTTL + time.Second)
	if _, ok, _ := s.LookupToken("agl_revokeme", clock); ok {
		t.Error("token still authenticated after the file was emptied")
	}
	// And the listing agrees, so an operator checking the inventory sees it gone.
	list, err := s.ListTokens()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Errorf("ListTokens still reports %d tokens after revocation", len(list))
	}
}

// A malformed file mid-flight is a typo, not a revocation, so it must fail CLOSED
// rather than keep serving a half-understood declaration.
func TestBootstrapTokenFileMalformedFailsClosed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "decl")
	if err := os.WriteFile(path, []byte("seats:config:"+hashOf("agl_good")), 0o600); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 9, 26, 9, 0, 0, 0, time.UTC)
	clock := t0
	s := New(t.TempDir(), WithBootstrapTokenFile(t0, path), withClock(func() time.Time { return clock }))
	if _, ok, _ := s.LookupToken("agl_good", t0); !ok {
		t.Fatal("token did not authenticate to begin with")
	}
	// Exactly the zsh `:c` corruption that hit the real seeding: three fields.
	if err := os.WriteFile(path, []byte("seats:config:"+hashOf("agl_good")+"odeN-seats"), 0o600); err != nil {
		t.Fatal(err)
	}
	clock = t0.Add(bootstrapFileTTL + time.Second)
	if _, ok, _ := s.LookupToken("agl_good", clock); ok {
		t.Error("a malformed declaration kept authenticating; it must fail closed")
	}
}

// A declaration file that is malformed at startup must fail the daemon, exactly
// as a malformed inline value does.
func TestBootstrapTokenFileMalformedAtStartupIsFatal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "decl")
	if err := os.WriteFile(path, []byte("not-a-declaration"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(t.TempDir(), WithBootstrapTokenFile(time.Now(), path))
	if err := s.ValidateBootstrapTokens(); err == nil {
		t.Error("ValidateBootstrapTokens accepted a malformed declaration file")
	}
}

// A missing file is not an error: the deployment may not have seeded one yet.
// A configured path that is not there is far more often a typo than an intended
// empty state, so it must fail startup rather than silently deny everything.
func TestBootstrapTokenFileMissingIsFatalAtStartup(t *testing.T) {
	s := New(t.TempDir(), WithBootstrapTokenFile(time.Now(), filepath.Join(t.TempDir(), "absent")))
	if err := s.ValidateBootstrapTokens(); err == nil {
		t.Error("ValidateBootstrapTokens accepted a configured path that does not exist")
	}
	if _, ok, _ := s.LookupToken("agl_anything", time.Now()); ok {
		t.Error("something authenticated with no declaration file")
	}
}

// An operator who wants no declared tokens presents an EMPTY file, which is the
// supported way to say so.
func TestBootstrapTokenFileEmptyIsAcceptedAtStartup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "decl")
	if err := os.WriteFile(path, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(t.TempDir(), WithBootstrapTokenFile(time.Now(), path))
	if err := s.ValidateBootstrapTokens(); err != nil {
		t.Errorf("ValidateBootstrapTokens on an empty file: %v", err)
	}
}

// Setting both forms must be refused rather than resolved by a precedence rule.
func TestBootstrapBothFormsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "decl")
	if err := os.WriteFile(path, []byte("f:read:"+hashOf("agl_f")), 0o600); err != nil {
		t.Fatal(err)
	}
	inline, err := ParseBootstrapTokens("i:read:" + hashOf("agl_i"))
	if err != nil {
		t.Fatal(err)
	}
	s := New(t.TempDir(), WithBootstrapTokens(time.Now(), inline), WithBootstrapTokenFile(time.Now(), path))
	if err := s.ValidateBootstrapTokens(); err == nil {
		t.Error("both an inline declaration and a file were accepted")
	}
}

// The likeliest mistake in this file is pasting the token PLAINTEXT where the
// digest belongs. The parser quotes the offending entry in its error, so logging
// that error would write the credential to the log on every refresh. It must not.
func TestBootstrapTokenFileMalformedDoesNotLogItsContents(t *testing.T) {
	const plaintext = "agl_SUPERSECRETPLAINTEXT"
	path := filepath.Join(t.TempDir(), "decl")
	if err := os.WriteFile(path, []byte("seats:config:"+plaintext), 0o600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	s := New(t.TempDir(), WithBootstrapTokenFile(time.Now(), path))
	if _, ok, _ := s.LookupToken(plaintext, time.Now()); ok {
		t.Error("a malformed declaration authenticated")
	}
	out := buf.String()
	if out == "" {
		t.Fatal("no diagnostic was logged at all for a malformed file")
	}
	if strings.Contains(out, plaintext) {
		t.Errorf("the token plaintext was written to the log:\n%s", out)
	}
	if strings.Contains(out, "SUPERSECRET") {
		t.Errorf("part of the plaintext leaked into the log:\n%s", out)
	}
}

// Finding from review: the TTL was compared across two clock domains, so a
// real-clock reader (ListTokens) could stamp the field and pin the injected-clock
// auth path forever -- meaning a revoked token authenticated indefinitely. With
// one store clock, interleaving the readers must not affect rotation.
func TestBootstrapTokenFileRotatesAfterOtherReaders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "decl")
	if err := os.WriteFile(path, []byte("seats:config:"+hashOf("agl_old")), 0o600); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 9, 26, 9, 0, 0, 0, time.UTC)
	clock := t0
	s := New(t.TempDir(), WithBootstrapTokenFile(t0, path), withClock(func() time.Time { return clock }))
	if _, ok, _ := s.LookupToken("agl_old", clock); !ok {
		t.Fatal("token did not authenticate to begin with")
	}
	// Readers that take no caller clock, interleaved before the rotation.
	if _, err := s.ListTokens(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.GetToken(BootstrapTokenIDPrefix + "seats"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("seats:config:"+hashOf("agl_new")), 0o600); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(bootstrapFileTTL + time.Second)
	if _, ok, _ := s.LookupToken("agl_new", clock); !ok {
		t.Error("rotation did not take effect after other readers ran — the TTL is pinned")
	}
	if _, ok, _ := s.LookupToken("agl_old", clock); ok {
		t.Error("the revoked token still authenticates")
	}
}

// A declaration naming a registered operator is refused at authentication, so it
// must not appear in the listing either -- otherwise the inventory claims a live
// credential that every request is denied.
func TestImpersonatingDeclarationIsNotListed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "decl")
	if err := os.WriteFile(path, []byte("seats:config:"+hashOf("agl_imp")+":alice"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(t.TempDir(), WithBootstrapTokenFile(time.Now(), path))
	id, err := NewUserHandle()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveUser(&User{ID: id, Name: "alice", DisplayName: "Alice", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.LookupToken("agl_imp", time.Now()); ok {
		t.Fatal("an impersonating declaration authenticated")
	}
	list, err := s.ListTokens()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Errorf("listing reports %d tokens that cannot authenticate: %+v", len(list), list)
	}
	if _, ok, _ := s.GetToken(BootstrapTokenIDPrefix + "seats"); ok {
		t.Error("GetToken reports an impersonating declaration as live")
	}
}
