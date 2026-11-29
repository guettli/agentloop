package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A `claude setup-token` credential is the second way the fleet can
// authenticate the `claude` agent, alongside the subscription OAuth session in
// $HOME/.claude/.credentials.json that the Reconnect-Claude flow writes.
//
// `claude setup-token` mints a long-lived (one-year) subscription OAuth token —
// an `sk-ant-oat…` string the CLI reads from the CLAUDE_CODE_OAUTH_TOKEN
// environment variable — so a fleet on it needs one human rotation a year
// instead of a reconnect every time the ~24d session lapses (issue #1352).
//
// Why a file and not a Secret or a new RPC: agentCredentials["claude"].entries
// (internal/runstore) already packs the whole $HOME/.claude directory into the
// credential blob a PV-free worker pulls from the leader, so a token stored
// INSIDE that directory reaches every worker over the one audited credential
// path Claude auth already uses. A second delivery mechanism would mean two
// places that can disagree about what the fleet is authenticated as.
//
// Why the token is never put in the daemon's own environment: StartSpec.
// buildCmdEnv overlays CLAUDE_CODE_OAUTH_TOKEN onto the acpx child's env only.
// os.Setenv would publish it to every other child and to any os.Environ() dump,
// which is exactly the leak the redaction boundary cannot catch after the fact.
//
// Precedence, which this whole design rests on, is both documented and
// verified. Claude Code's "Authentication precedence" list
// (code.claude.com/docs/en/authentication#authentication-precedence) ranks
// CLAUDE_CODE_OAUTH_TOKEN 5th and the `/login` credential in .credentials.json
// last at 7th, so the token wins whenever it is set — and .credentials.json
// stays usable as the fallback by simply not setting it. Confirmed against the
// claude binary in the worker image (2.1.281) with `claude auth status --json`,
// which names the credential it chose: a token alongside a VALID session file
// reports authMethod "oauth_token", and so does a token alongside an EXPIRED
// one — the state a lapsed fleet is actually in, and the case that would have
// forced the alternative design of deleting .credentials.json on mint.
//
// Ranks 2-4 — ANTHROPIC_AUTH_TOKEN, ANTHROPIC_API_KEY and apiKeyHelper — sit
// ABOVE CLAUDE_CODE_OAUTH_TOKEN, which is why claudeCredentialMode checks for
// an operator-supplied environment credential FIRST: when one is set, it is the
// credential in use and a managed token on disk is not.
//
// One constraint this mode inherits: `claude --bare` does not read
// CLAUDE_CODE_OAUTH_TOKEN at all (it accepts only ANTHROPIC_API_KEY or
// apiKeyHelper). agentloop never passes --bare, and must not start: a bare run
// would silently ignore a setup-token and fail auth with the token sitting
// right there.

// claudeSetupTokenEnvVar is the environment variable the claude CLI reads a
// long-lived setup-token from. It is also listed in
// claudeSubscriptionOAuthOverrideEnv: an OPERATOR-supplied value there means
// "we know nothing about this credential, skip the preflight", whereas an
// agentloop-managed token file means "we minted it and know its expiry".
const claudeSetupTokenEnvVar = "CLAUDE_CODE_OAUTH_TOKEN"

// claudeSetupTokenFile is the agentloop-managed token store, deliberately
// inside $HOME/.claude so runstore.CredentialEntries already covers it (adding
// a new top-level entry would also trip the two tripwire tests that guard that
// list). The leading dot and the `agentloop-` prefix keep it clearly ours and
// out of the way of files Claude Code itself owns.
const claudeSetupTokenFile = ".agentloop-setup-token.json"

// claudeStagedSetupTokenDir holds material captured from a mint but not yet
// proven to work: token records, and the raw terminal output of a capture the
// daemon could not parse.
//
// `claude setup-token` prints a minted token ONCE. Anything that goes wrong
// between printing it and storing it destroys a year-long credential -- which is
// exactly what happened on 2026-10-03, twice. So a capture is written here
// first, before it is verified and before it becomes the credential the fleet
// authenticates with.
//
// DELIBERATELY OUTSIDE $HOME/.claude. runstore's agentCredentials packs that
// whole directory into the credential blob served to every PV-free worker, so a
// staged file there would ship an UNVERIFIED (possibly API-rejected) token to
// every worker Pod in the fleet. Nothing packs $HOME/.agentloop.
//
// Files are named per capture and never overwritten: a second mint must not
// silently replace the token a previous failure promised was not lost.
const claudeStagedSetupTokenDir = ".agentloop/staged-setup-tokens"

// claudeSetupTokenLifetime is how long a setup-token lasts when nothing better
// is known: `claude setup-token` announces "long-lived (1-year) auth token" and
// the published docs say "generate a one-year OAuth token". It is the LAST
// resort behind a real expiry parsed from the CLI and an operator-supplied one,
// which is why a record derived from it is labelled "estimated" — see
// ClaudeSetupToken.ExpiresAtSource.
const claudeSetupTokenLifetime = 365 * 24 * time.Hour

// ClaudeSetupTokenExpiringSoonWindow is how far ahead of a setup-token's expiry
// the status endpoint starts flagging it as expiring soon.
//
// It is 30 days, not the 7 the subscription session uses
// (claudeAuthExpiringSoonWindow): rotating a setup-token is a deliberate human
// chore that needs a browser and a subscription login, not a mid-run surprise,
// so the heads-up has to be long enough to schedule rather than long enough to
// react.
const ClaudeSetupTokenExpiringSoonWindow = 30 * 24 * time.Hour

// Sources for ClaudeSetupToken.ExpiresAt, in the precedence they are chosen in.
// Stored as data rather than a bool so the UI can say WHY a date is
// trustworthy, and so a later CLI version that does print an expiry can upgrade
// an "estimated" record in place.
const (
	// ClaudeSetupTokenSourceCLI is a real expiry printed by `claude setup-token`
	// and parsed out of its output.
	ClaudeSetupTokenSourceCLI = "cli"
	// ClaudeSetupTokenSourceOperator is the expiry the operator typed in,
	// copied from what Anthropic showed them.
	ClaudeSetupTokenSourceOperator = "operator"
	// ClaudeSetupTokenSourceEstimated is MintedAt+claudeSetupTokenLifetime — a
	// guess, and labelled as one everywhere it is surfaced.
	ClaudeSetupTokenSourceEstimated = "estimated"
)

// Credential modes a `claude` run can authenticate in. Reported on
// ClaudeCredentialState.Mode and recorded on every run outcome so a failing
// run's credential provider is readable from the logs after the fact.
const (
	// ClaudeCredentialModeOAuth is the subscription OAuth session in
	// $HOME/.claude/.credentials.json — the documented, recommended default.
	ClaudeCredentialModeOAuth = "oauth"
	// ClaudeCredentialModeSetupToken is an agentloop-managed long-lived
	// setup-token (experimental, see the Web UI gate).
	ClaudeCredentialModeSetupToken = "setup-token"
	// ClaudeCredentialModeOperatorEnv is an operator-supplied credential in the
	// worker environment (CLAUDE_CODE_OAUTH_TOKEN, ANTHROPIC_API_KEY,
	// ANTHROPIC_AUTH_TOKEN, ANTHROPIC_BASE_URL). agentloop knows nothing about
	// its expiry, so no preflight and no expiry reporting apply.
	ClaudeCredentialModeOperatorEnv = "operator-env"
	// ClaudeCredentialModeModelProxy means the run used no Claude credential:
	// the daemon's model proxy put in MODEL_PROXY_API_KEY (#1585). It is only
	// recorded on a model-proxy hold (#1591), never derived from $HOME.
	ClaudeCredentialModeModelProxy = "model-proxy"
)

// ClaudeSetupToken is the agentloop-managed long-lived setup-token record.
type ClaudeSetupToken struct {
	// Token is the raw `sk-ant-oat…` string handed to the CLI as
	// CLAUDE_CODE_OAUTH_TOKEN. It is never logged, never returned over the API
	// and never stored anywhere but this 0600 file.
	Token string `json:"token"`
	// MintedAt is when agentloop accepted the token, and the base an estimated
	// expiry is computed from.
	MintedAt time.Time `json:"mintedAt"`
	// ExpiresAt is when the token stops working, per ExpiresAtSource.
	ExpiresAt time.Time `json:"expiresAt"`
	// ExpiresAtSource records where ExpiresAt came from, so a date nobody
	// verified is never presented as if Anthropic had confirmed it.
	ExpiresAtSource string `json:"expiresAtSource"`
	// Account is the signed-in email, when known. Cosmetic.
	Account string `json:"account,omitempty"`
}

// claudeSetupTokenPath is $HOME/.claude/.agentloop-setup-token.json.
func claudeSetupTokenPath(home string) string {
	return filepath.Join(home, ".claude", claudeSetupTokenFile)
}

// ClaudeStagedSetupTokenDir is $HOME/.agentloop/staged-setup-tokens. Exported
// because an operator told "your token is staged" needs to be told where, and
// the message is built in internal/webui.
func ClaudeStagedSetupTokenDir(home string) string {
	return filepath.Join(home, claudeStagedSetupTokenDir)
}

// NewClaudeSetupToken builds a record for a token accepted at now. A zero
// expiresAt falls through to the estimated MintedAt+claudeSetupTokenLifetime
// and is labelled as such; a non-zero one is recorded with the given source.
//
// source must be one of the ClaudeSetupTokenSource* constants. An unknown
// source is an error rather than a silent downgrade: the label is the whole
// point of the field, so getting it wrong would make the UI lie.
func NewClaudeSetupToken(token string, now, expiresAt time.Time, source string) (ClaudeSetupToken, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return ClaudeSetupToken{}, errors.New("setup-token is empty")
	}
	if expiresAt.IsZero() {
		return ClaudeSetupToken{
			Token:           token,
			MintedAt:        now,
			ExpiresAt:       now.Add(claudeSetupTokenLifetime),
			ExpiresAtSource: ClaudeSetupTokenSourceEstimated,
		}, nil
	}
	switch source {
	case ClaudeSetupTokenSourceCLI, ClaudeSetupTokenSourceOperator:
	default:
		return ClaudeSetupToken{}, fmt.Errorf("unknown setup-token expiry source %q", source)
	}
	return ClaudeSetupToken{
		Token:           token,
		MintedAt:        now,
		ExpiresAt:       expiresAt,
		ExpiresAtSource: source,
	}, nil
}

// WriteClaudeSetupToken persists tok to $HOME/.claude/.agentloop-setup-token.json
// at 0600, via a temp file and a rename so a concurrent reader (or a credential
// archive being packed) never observes a half-written token.
func WriteClaudeSetupToken(home string, tok ClaudeSetupToken) error {
	return writeSetupTokenFile(claudeSetupTokenPath, home, tok)
}

// WriteStagedClaudeSetupToken persists a captured-but-unproven token and returns
// the path it was written to, 0600, atomically. Written BEFORE verification, so
// a token the API rejects is preserved rather than lost -- see
// claudeStagedSetupTokenDir. Never overwrites: each capture gets its own file.
func WriteStagedClaudeSetupToken(home string, tok ClaudeSetupToken) (string, error) {
	if home == "" {
		return "", errors.New("HOME is not set; cannot locate the Claude credentials directory")
	}
	if strings.TrimSpace(tok.Token) == "" {
		return "", errors.New("setup-token is empty")
	}
	out, err := json.MarshalIndent(tok, "", "  ")
	if err != nil {
		return "", err
	}
	path, err := stagedPath(home, "token", "json", tok.MintedAt)
	if err != nil {
		return "", err
	}
	return path, writeFileAtomic(path, append(out, '\n'))
}

// WriteStagedClaudeSetupTokenCapture persists the RAW terminal output of a mint
// the daemon could not parse, and returns the path.
//
// Without this, a capture the parser refuses is a destroyed credential: the
// token was minted, printed once, and is in these bytes somewhere. Refusing is
// the right call -- a half-read token would park the fleet -- but it must not
// also throw the evidence away.
// Returns the path of the raw capture and, separately, of the readable copy --
// empty when that one was not written. The caller must not derive the sidecar's
// name itself: a message naming a file that is not there turns a safety net into
// false hope, and only the writer knows what it managed to write.
func WriteStagedClaudeSetupTokenCapture(home string, raw []byte, rendered string, now time.Time) (capture, sidecar string, err error) {
	if home == "" {
		return "", "", errors.New("HOME is not set; cannot locate the Claude credentials directory")
	}
	path, err := stagedPath(home, "capture", "pty", now)
	if err != nil {
		return "", "", err
	}
	if err := writeFileAtomic(path, raw); err != nil {
		return "", "", err
	}
	// A sidecar of the SCREEN, not the stream. Raw pty bytes are unreadable by
	// anything but the replay that just refused them, which would leave an
	// operator eyeballing kilobytes of escapes to find the token they just paid
	// for. Best-effort: the raw bytes above are the thing that must not be lost.
	if rendered == "" {
		return path, "", nil
	}
	readable := strings.TrimSuffix(path, ".pty") + ".screen.txt"
	if err := writeFileAtomic(readable, []byte(rendered)); err != nil {
		return path, "", fmt.Errorf("wrote the raw capture to %s but could not write the readable copy: %w", path, err)
	}
	return path, readable, nil
}

// ReadStagedClaudeSetupToken returns the staged record at path.
func ReadStagedClaudeSetupToken(path string) (ClaudeSetupToken, bool) {
	return readSetupTokenFile(func(string) string { return path }, path)
}

// stagedFileScanLimit caps how much of a staged file is read while looking for a
// token. Captures are a few kilobytes; a larger file is not one of ours.
const stagedFileScanLimit = 4 << 20

// RemoveStagedSetupTokenFiles drops every staged FILE for which holds reports
// that it carries the credential, and returns how many it removed. Called once a
// token has become the real credential, so no copy of a LIVE one lingers in
// cleartext outside the credential store.
//
// Every form counts, not just the JSON records: a raw .pty capture, its rendered
// sidecar and a .tmp left by a crash between write and rename all hold the token
// too, and an operator who recovers one from a capture and pastes it would
// otherwise leave the live credential sitting there for ever.
//
// The predicate comes from the CALLER because recognising a token in terminal
// output needs the escape grammar, which lives in internal/webui. Three rounds
// of this leak were fixed with a plain substring match before it was noticed
// that a raw capture never spells the token out: the CLI splits it with its own
// colour change, and the digits inside those escapes land between the halves.
func RemoveStagedSetupTokenFiles(home string, holds func(data []byte) bool) (int, error) {
	if home == "" {
		return 0, errors.New("HOME is not set; cannot locate the Claude credentials directory")
	}
	if holds == nil {
		return 0, errors.New("no predicate: refusing to guess which staged files hold the credential")
	}
	dir := ClaudeStagedSetupTokenDir(home)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	removed := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		path := filepath.Join(dir, e.Name())
		if info, err := e.Info(); err != nil || info.Size() > stagedFileScanLimit {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if !holds(data) {
			continue
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

// stagedPath names a capture file after the moment it was taken, with a counter
// so two captures in the same second cannot collide.
func stagedPath(home, kind, ext string, now time.Time) (string, error) {
	dir := ClaudeStagedSetupTokenDir(home)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	stamp := now.UTC().Format("20060102T150405Z")
	for n := range 100 {
		name := fmt.Sprintf("%s-%s.%s", kind, stamp, ext)
		if n > 0 {
			name = fmt.Sprintf("%s-%s-%d.%s", kind, stamp, n, ext)
		}
		path := filepath.Join(dir, name)
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return path, nil
		}
	}
	return "", fmt.Errorf("could not find an unused name for a staged %s in %s", kind, dir)
}

func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func writeSetupTokenFile(pathFor func(string) string, home string, tok ClaudeSetupToken) error {
	if home == "" {
		return errors.New("HOME is not set; cannot locate the Claude credentials directory")
	}
	if strings.TrimSpace(tok.Token) == "" {
		return errors.New("setup-token is empty")
	}
	out, err := json.MarshalIndent(tok, "", "  ")
	if err != nil {
		return err
	}
	path := pathFor(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(out, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ReadClaudeSetupToken returns the stored setup-token record. ok is false when
// there is none: an unset HOME, an absent file, malformed JSON or an empty
// token. There is no partial success — a record we cannot read is not a
// credential, and reporting one would make every mode-aware predicate below
// describe a token that does not exist.
//
// An unknown or empty expiresAtSource on an otherwise valid record reads as
// "estimated" rather than as a parse failure, so a record written by a future
// version (or hand-edited) still authenticates the fleet; it is only the
// trustworthiness of the DATE that degrades, and "estimated" is the honest
// label for a date of unknown provenance.
func ReadClaudeSetupToken(home string) (ClaudeSetupToken, bool) {
	return readSetupTokenFile(claudeSetupTokenPath, home)
}

func readSetupTokenFile(pathFor func(string) string, home string) (ClaudeSetupToken, bool) {
	if home == "" {
		return ClaudeSetupToken{}, false
	}
	data, err := os.ReadFile(pathFor(home))
	if err != nil {
		return ClaudeSetupToken{}, false
	}
	var tok ClaudeSetupToken
	if err := json.Unmarshal(data, &tok); err != nil {
		return ClaudeSetupToken{}, false
	}
	if strings.TrimSpace(tok.Token) == "" {
		return ClaudeSetupToken{}, false
	}
	switch tok.ExpiresAtSource {
	case ClaudeSetupTokenSourceCLI, ClaudeSetupTokenSourceOperator:
	default:
		tok.ExpiresAtSource = ClaudeSetupTokenSourceEstimated
	}
	if tok.ExpiresAt.IsZero() {
		tok.ExpiresAt = tok.MintedAt.Add(claudeSetupTokenLifetime)
		tok.ExpiresAtSource = ClaudeSetupTokenSourceEstimated
	}
	return tok, true
}

// RemoveClaudeSetupToken deletes the stored token, reverting the fleet to the
// subscription OAuth session in .credentials.json. An absent file is success.
func RemoveClaudeSetupToken(home string) error {
	if home == "" {
		return errors.New("HOME is not set; cannot locate the Claude credentials directory")
	}
	if err := os.Remove(claudeSetupTokenPath(home)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// claudeSetupTokenValid reports whether a stored setup-token exists and has not
// yet reached its expiry. Note what this cannot know: a token revoked
// server-side, and a token whose expiry is only "estimated", both look valid
// here. The auth hold a failing run arms is the ground truth for those — which
// is why the hold's remediation copy has to be mode-aware (issue #1352).
func claudeSetupTokenValid(home string, now time.Time) bool {
	tok, ok := ReadClaudeSetupToken(home)
	if !ok {
		return false
	}
	return tok.ExpiresAt.After(now)
}

// claudeSetupTokenFingerprint returns a short, stable digest of the stored
// setup-token, or "" when there is none. It mirrors CredentialsFingerprint so a
// cooldown record can identify the credential that failed without the raw token
// ever reaching a state file — and so re-minting releases the hold on the next
// tick instead of waiting out the 30-minute backstop.
func claudeSetupTokenFingerprint(home string) string {
	tok, ok := ReadClaudeSetupToken(home)
	if !ok {
		return ""
	}
	sum := sha256.Sum256([]byte(tok.Token))
	return hex.EncodeToString(sum[:8])
}

// claudeSetupTokenModTime returns the mtime of the stored token file.
func claudeSetupTokenModTime(home string) (time.Time, bool) {
	if home == "" {
		return time.Time{}, false
	}
	info, err := os.Stat(claudeSetupTokenPath(home))
	if err != nil {
		return time.Time{}, false
	}
	return info.ModTime(), true
}

// claudeCredentialMode reports which credential a `claude` run in this process
// environment will authenticate with. It is the single rule every mode-aware
// predicate, the preflight and the run-outcome log share, so the UI, the logs
// and the guard can never describe different modes.
//
// The order mirrors Claude Code's own documented precedence: an operator-set
// environment credential outranks both files, and CLAUDE_CODE_OAUTH_TOKEN
// outranks the `/login` session in .credentials.json. "operator-env" therefore
// comes first — when it applies we know nothing about the credential's expiry
// and must claim nothing.
func claudeCredentialMode(home string) string {
	for _, k := range claudeSubscriptionOAuthOverrideEnv {
		if os.Getenv(k) != "" {
			return ClaudeCredentialModeOperatorEnv
		}
	}
	if _, ok := ReadClaudeSetupToken(home); ok {
		return ClaudeCredentialModeSetupToken
	}
	return ClaudeCredentialModeOAuth
}
