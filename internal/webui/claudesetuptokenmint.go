package webui

import (
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/agent"
)

// Minting a long-lived setup-token from the daemon: `claude setup-token` driven
// under a pty, the same way the reconnect flow drives `claude auth login`
// (issue #1352). The store, the delivery to workers and the expiry accounting
// live in internal/agent/setuptoken.go; the paste path — where the operator runs
// the command themselves and pastes the result — lives in claudesetuptoken.go.
//
// Why both. Paste cannot fail for environmental reasons, so it is the guarantee
// that a token can always be supplied, and it shipped first for that reason.
// Minting here is better when it works: the operator needs no `claude` binary of
// their own, the token goes from the pty straight into the 0600 store without
// passing through a clipboard or a terminal scrollback, and — the part paste
// cannot do — the CLI tells us the token's REAL validity, so the stored expiry is
// sourced rather than estimated.
//
// Everything up to the pasted code is claudeAuth.startFlow. What differs is the
// success check, and it differs completely: `setup-token` writes no file. It
// prints the token to the terminal and the flow ends, so "succeeded" means an
// sk-ant-oat01… token appeared in the pty buffer. This is the one place in the
// daemon that reads a credential out of terminal output, which is why the buffer
// must stay raw (see scrapeMintedSetupToken) and why nothing here logs or returns
// the token.
//
// EXPERIMENTAL, and off by default: both entry points sit behind the same
// AGENTLOOP_CLAUDE_SETUP_TOKEN gate as the paste path.

// claudeSetupTokenArgs is the subcommand that mints a long-lived token.
//
// Verified against the real binary in the worker image (claude-code 2.1.281, the
// version #1441's Step 0 pinned — an earlier draft of this comment said 2.1.287,
// which was never the version anyone ran): the subcommand takes no arguments at
// all — `-h` is its only option — and under a pty it prints the same
// oauth/authorize URL the login flow does, then prompts
// "Paste code here if prompted > ".
var claudeSetupTokenArgs = []string{"setup-token"}

// mintedSetupTokenRE finds a minted token in RAW pty output.
//
// The trailing non-token byte is required, not cosmetic. A pty read returns
// whatever has arrived, and awaitCode polls every 200ms, so the buffer can
// legitimately end in the middle of the token — and without a terminator this
// would match the prefix and store a truncated string as the whole fleet's
// credential, with no error anywhere. One byte past the token proves the CLI
// finished printing it. The real binary renders the token with a colour
// attribute, so the terminator is in practice the trailing ESC.
//
// The length is deliberately unconstrained here: validateSetupTokenShape is the
// single authority on what a usable token looks like, shared with the paste path.
// Matching loosely and validating once means a CLI that printed something
// unusable is REPORTED as such, instead of silently never matching and leaving
// the operator with a flow that times out for no stated reason.
var mintedSetupTokenRE = regexp.MustCompile(`(sk-ant-oat01[A-Za-z0-9_-]*)[^A-Za-z0-9_-]`)

// claudeMintedExpiryRE matches the validity the CLI prints above the token, on a
// NORMALIZED copy of the output — see normalizePtyText for why the pattern has no
// spaces in it.
//
// The shape is pinned to the SHIPPED RENDERER, read out of the bundled cli.js,
// which formats the token screen as
//
//	Your OAuth token (valid for <duration>):
//	<token>
//	Store this token securely. You won't be able to see it again.
//
// and derives <duration> from the token's own expiry with
//
//	let days = Math.round(seconds / 86400)
//	if (days < 1) return "less than a day"
//	if (days === 365) return "1 year"
//	return `${days} ${plural(days, "day")}`
//
// so the vocabulary is closed and not localized: "less than a day", "1 year", or
// a whole number of days. That makes it parseable, and it is a REAL expiry — the
// CLI computed it from the credential it just minted, not from a documented
// lifetime. It is rounded to whole days, so a parsed date is within ~12h of the
// truth, which is immaterial against the 30-day heads-up window and is why the
// record is still labelled "cli" rather than being downgraded.
//
// HOW FAR THAT IS VERIFIED, because it is less far than the rest of this file.
// #1441's Step 0 answered "does it print an expiry?" with NO, from the CLI's
// --help output and the public docs. This supersedes that on the strength of the
// renderer source — but the success screen itself has never been OBSERVED,
// because reaching it requires a real browser consent against a real
// subscription, which no test and no CI run can do. So the fixtures below are
// transcriptions of that source, not captures, and AGENTS.md is explicit that a
// hand-written fixture only proves the code agrees with its author.
//
// That is survivable precisely because of mintedSetupTokenExpiry's fall-through:
// if the real screen words this differently, the parse misses, the record is
// stored as "estimated", and the UI says so. The cost of being wrong here is the
// sourced date, never the token. Capture a real screen on the next rotation and
// this comment can become a claim instead of an inference.
var claudeMintedExpiryRE = regexp.MustCompile(`YourOAuthtoken\(validfor(lessthanaday|1year|(\d{1,5})days?)\):`)

// claudeMintedExpiryUnknownWindow is the expiry recorded when the CLI says the
// token is valid for "less than a day".
//
// That string means Math.round(seconds/86400) < 1, i.e. under twelve hours — so
// twelve hours is the exact upper bound the CLI's own statement implies, not a
// guess. It should never happen for a setup-token; recording the bound rather
// than a year is what makes the UI shout immediately instead of parking a dead
// credential behind a reassuring date.
const claudeMintedExpiryUnknownWindow = 12 * time.Hour

// StartSetupTokenMint launches `claude setup-token` under a pty and returns the
// authorize URL it prints. The caller must be authenticated and the experimental
// gate must be open (both enforced by the HTTP handler).
func (c *claudeAuth) StartSetupTokenMint() (string, error) {
	return c.startFlow(flowSetupToken, claudeSetupTokenArgs)
}

// SubmitSetupTokenMintCode feeds the pasted authorization code to the in-flight
// mint session and, when the CLI prints a token, stores it — switching the fleet
// to setup-token mode.
//
// The store write happens inside the polled success check, at the one moment a
// whole token is visible, and is atomic (temp-file + rename in the store), so an
// in-flight run reads either the old token or the new one and never a truncated
// file.
func (c *claudeAuth) SubmitSetupTokenMintCode(code string) (claudeAuthStatus, error) {
	// Checked BEFORE currentSession, which marks the session as submitted: a
	// return after that claim without finishing the session leaves it wedged as
	// InProgress until the reaper, refusing every later code (#1449 review).
	if c.home == "" {
		return claudeAuthStatus{}, fmt.Errorf("HOME is not set; cannot locate the Claude credentials directory")
	}
	sess, err := c.currentSession(flowSetupToken)
	if err != nil {
		return claudeAuthStatus{}, err
	}
	slog.Info("submitting the authorization code", "component", "webui", "subsystem", "claude-auth", "flow", flowSetupToken, "code_len", len(code))

	if err := c.awaitCode(sess, code, func() (bool, error) {
		out := sess.snapshot()
		token := scrapeMintedSetupToken(out)
		if token == "" {
			return false, nil
		}
		// The same shape check the paste path applies, so a token the daemon
		// minted and a token an operator pasted cannot be held to different
		// standards. The message never echoes the input.
		if err := validateSetupTokenShape(token); err != nil {
			return false, fmt.Errorf("claude printed something that is not a usable setup-token: %w", err)
		}
		now := c.now()
		expiresAt, source := mintedSetupTokenExpiry(out, now)
		rec, err := agent.NewClaudeSetupToken(token, now, expiresAt, source)
		if err != nil {
			return false, err
		}
		rec.Account = readClaudeAccount(c.home)
		c.mu.Lock()
		defer c.mu.Unlock()
		if err := agent.WriteClaudeSetupToken(c.home, rec); err != nil {
			return false, fmt.Errorf("store the minted setup-token: %w", err)
		}
		// No token, and no digest of one, in the log — only what an operator
		// needs to know about the credential the fleet just switched to.
		slog.Info("minted and stored a long-lived claude setup-token", "component", "webui", "subsystem", "claude-auth",
			"expires_at", rec.ExpiresAt.UTC().Format(time.RFC3339), "expires_at_source", rec.ExpiresAtSource)
		return true, nil
	}); err != nil {
		// A token was printed but not captured: the operator has just spent a
		// one-time credential, so say what the layout looked like rather than
		// making them mint another one to find out.
		if diag := mintScrapeDiagnosis(sess.snapshot()); diag != nil {
			slog.Error("the mint flow printed a token the scrape could not use", append(diag,
				"component", "webui", "subsystem", "claude-auth", "flow", flowSetupToken,
				"reason", redact(err.Error()))...)
		}
		return claudeAuthStatus{}, err
	}
	return c.Status(), nil
}

// scrapeMintedSetupToken returns the token in pty output, or "" when no complete
// one has been printed yet.
//
// It must never be given redacted text: redact() turns exactly this string into
// "[redacted]", so scraping a redacted buffer could not succeed and the flow
// would fail with the credential sitting right there. redact() belongs on the
// error paths — lastLine, detectAuthError, ptyTail.
//
// ANSI sequences are stripped first, and that is the whole fix of #1456. The
// renderer chunks a long string into coloured pieces -- the same way it emits
// the 346-character authorize URL as five segments -- so the raw buffer can hold
//
//	sk-ant-oat01AAAA…[39m[38;5;246m…BBBB
//
// and a pattern over raw bytes then matches a truncated token, or none at all
// when a piece boundary lands inside the prefix. That is what happened in prod:
// the CLI minted the token, printed it, and the daemon reported "the flow exited
// without completing" -- and the token is printed once, so it was lost.
//
// NEWLINES ARE KEPT (unlike normalizePtyText, which the expiry prose needs): the
// token ends its line, and the next line begins "Store this token securely", so
// text joined across the newline would be scraped as part of the token and
// stored as the fleet's credential. Whitespace inside the line is kept for the
// same reason -- the renderer positions words with cursor moves rather than
// spaces, so a space here is a real boundary.
//
// The longest match wins. There is only ever one token on the screen; preferring
// the longest means a stray short run cannot shadow it.
func scrapeMintedSetupToken(raw string) string {
	best := ""
	for _, m := range mintedSetupTokenRE.FindAllStringSubmatch(stripANSI(raw), -1) {
		if len(m[1]) > len(best) {
			best = m[1]
		}
	}
	return best
}

// mintScrapeDiagnosis describes a token the scrape could not use, carrying no
// part of it: booleans for where the prefix is visible, the length of the run
// after it, and how many escape sequences sit in that run in the raw buffer.
//
// It exists because the alternative is another attempt: the CLI shows a minted
// token once, so every diagnostic retry costs the operator a real year-long
// credential. Returns nil when no token was printed at all, which is the
// ordinary failure and needs no extra record.
func mintScrapeDiagnosis(raw string) []any {
	clean := stripANSI(raw)
	normalized := normalizePtyText(raw)
	if !strings.Contains(raw, setupTokenPrefix) &&
		!strings.Contains(clean, setupTokenPrefix) &&
		!strings.Contains(normalized, setupTokenPrefix) {
		return nil
	}
	diag := []any{
		"prefix_in_raw", strings.Contains(raw, setupTokenPrefix),
		"prefix_in_stripped", strings.Contains(clean, setupTokenPrefix),
		"prefix_in_normalized", strings.Contains(normalized, setupTokenPrefix),
		"stripped_run_len", tokenRunLen(clean),
		"raw_run_len", tokenRunLen(raw),
		"escapes_in_raw_run", strings.Count(rawTokenWindow(raw), "\x1b"),
	}
	return diag
}

// tokenRunLen is the length of the token-alphabet run starting at the prefix, or
// 0 when the prefix is not there. A short run is a chunked token; a run longer
// than a token is one joined to its neighbours.
func tokenRunLen(s string) int {
	i := strings.Index(s, setupTokenPrefix)
	if i < 0 {
		return 0
	}
	n := 0
	for _, r := range s[i:] {
		if !isTokenRune(r) {
			break
		}
		n++
	}
	return n
}

// rawTokenWindow is the raw bytes from the prefix to the end of its line, capped,
// so the escapes inside a chunked token can be counted without logging any of it.
func rawTokenWindow(raw string) string {
	i := strings.Index(raw, setupTokenPrefix)
	if i < 0 {
		return ""
	}
	w := raw[i:]
	if nl := strings.IndexByte(w, '\n'); nl >= 0 {
		w = w[:nl]
	}
	if len(w) > 600 {
		w = w[:600]
	}
	return w
}

func isTokenRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-'
}

// mintedSetupTokenExpiry reads the validity the CLI printed above the token and
// turns it into an absolute expiry.
//
// A missing or unrecognised line yields the zero time and the estimated source,
// which the store turns into the labelled MintedAt+1y guess — the honest outcome
// if a future CLI reworks that screen. It is not an error: refusing to store a
// token the operator just consented to, because a cosmetic line changed wording,
// would be the worse failure.
func mintedSetupTokenExpiry(raw string, now time.Time) (time.Time, string) {
	m := claudeMintedExpiryRE.FindStringSubmatch(normalizePtyText(raw))
	if m == nil {
		return time.Time{}, agent.ClaudeSetupTokenSourceEstimated
	}
	if m[1] == "lessthanaday" {
		return now.Add(claudeMintedExpiryUnknownWindow), agent.ClaudeSetupTokenSourceCLI
	}
	if m[1] == "1year" {
		// The renderer emits this for exactly 365 rounded days.
		return now.Add(365 * 24 * time.Hour), agent.ClaudeSetupTokenSourceCLI
	}
	days, err := strconv.Atoi(m[2])
	if err != nil || days < 1 {
		return time.Time{}, agent.ClaudeSetupTokenSourceEstimated
	}
	return now.Add(time.Duration(days) * 24 * time.Hour), agent.ClaudeSetupTokenSourceCLI
}

// normalizePtyText strips ANSI sequences AND all whitespace, so a pattern can be
// matched against the CLI's prose regardless of how its renderer laid it out.
//
// This is not tidiness. The binary's TUI positions every word with a cursor-move
// escape instead of printing spaces — captured verbatim from the real pty:
//
//	\x1b[2GThis\x1b[7Gwill\x1b[12Gguide\x1b[18Gyou\x1b[22Gthrough\x1b[30Glong-lived
//
// so stripANSI alone leaves "Thiswillguideyouthroughlong-lived" and a pattern
// written with the spaces a human sees would never match. Removing whitespace on
// both sides of the comparison makes the match work for that rendering and for a
// plainly-spaced one alike, which is what the fake binary in the tests emits.
func normalizePtyText(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range stripANSI(raw) {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\v' || r == '\f' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// --- HTTP handlers -----------------------------------------------------------

// handleClaudeSetupTokenMintStart (POST /api/v1/claude-auth/setup-token/start)
// launches `claude setup-token` and returns the authorize URL to open.
func (s *Server) handleClaudeSetupTokenMintStart(w http.ResponseWriter, r *http.Request) {
	if !s.setupTokenEntryAllowed(w, r) {
		return
	}
	url, err := s.claudeAuth.StartSetupTokenMint()
	if err != nil {
		slog.Error("failed to start the setup-token mint flow", "component", "webui", "subsystem", "claude-auth",
			"reason", redact(err.Error()))
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": url})
}

// handleClaudeSetupTokenMintCode (POST /api/v1/claude-auth/setup-token/code)
// submits the pasted authorization code and returns the new status on success.
func (s *Server) handleClaudeSetupTokenMintCode(w http.ResponseWriter, r *http.Request) {
	if !s.setupTokenEntryAllowed(w, r) {
		return
	}
	code, ok := decodeAuthCode(w, r)
	if !ok {
		return
	}
	st, err := s.claudeAuth.SubmitSetupTokenMintCode(code)
	if err != nil {
		// awaitCode logs the detail (with the pty tail); this is the outcome the
		// operator's browser actually got, including the failures that never
		// reach awaitCode at all — no flow in progress, unset HOME.
		slog.Error("the setup-token mint flow did not accept the code", "component", "webui", "subsystem", "claude-auth",
			"reason", redact(err.Error()))
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}
