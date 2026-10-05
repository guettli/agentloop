package webui

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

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
// sk-ant-oat… token appeared in the pty buffer. This is the one place in the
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

	// staged is what the pty flow captured. Promotion happens after awaitCode
	// returns, not inside the callback: verification is a real API request, and
	// a request inside the 200ms poll loop would burn the code deadline.
	var staged agent.ClaudeSetupToken
	var stagedPath string
	// lastRendered throttles the screen replay: awaitCode polls five times a
	// second and a render is ~18ms, but a buffer that has not grown cannot have
	// gained a token. Throttling on LENGTH rather than on content is the point --
	// any content test before the render is what lost a credential (#1456).
	lastRendered := -1
	if err := c.awaitCode(sess, code, func() (bool, error) {
		out := sess.snapshot()
		if len(out) == lastRendered {
			return false, nil
		}
		lastRendered = len(out)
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
		// Persist BEFORE anything can reject it. The CLI prints a minted token
		// once, so every step between here and a durable file is a chance to
		// destroy a year-long credential -- which is what #1456 did, twice.
		path, err := agent.WriteStagedClaudeSetupToken(c.home, rec)
		if err != nil {
			return false, fmt.Errorf("stage the minted setup-token: %w", err)
		}
		// Read it back before going on. The promise made to the operator when a
		// verification fails is "the credential is not lost", and that promise
		// is only worth making if the file it points at can actually be read.
		if back, ok := agent.ReadStagedClaudeSetupToken(path); !ok || back.Token != rec.Token {
			return false, fmt.Errorf("staged the minted setup-token at %s but could not read it back", path)
		}
		staged, stagedPath = rec, path
		slog.Info("captured a minted setup-token, verifying before it becomes the fleet credential",
			"component", "webui", "subsystem", "claude-auth",
			"expires_at", rec.ExpiresAt.UTC().Format(time.RFC3339), "expires_at_source", rec.ExpiresAtSource)
		return true, nil
	}); err != nil {
		// A token may have been printed and not accepted: the operator has just
		// spent a one-time credential, so record what the screen looked like
		// rather than making them mint another one to find out.
		// The code was submitted and the flow failed, so a consent has been spent
		// and whatever the CLI printed is in these bytes. KEEP THEM, always --
		// with no test of whether anything in them looks like a token.
		//
		// This used to be gated on recognising a token in the output, and on
		// 2026-10-05 that cost a real credential: the recogniser searched the
		// stream as text before anything was rendered, so it declared a buffer
		// tokenless that in fact held one -- and the capture meant to preserve
		// precisely that case was gated on the same recogniser. A safety net may
		// not share a premise with the thing it catches. The asymmetry decides
		// it: an unnecessary capture is a small 0600 file, a missing one is a
		// year-long credential.
		out := sess.snapshot()
		capture, sidecar, captureErr := agent.WriteStagedClaudeSetupTokenCapture(c.home, []byte(out),
			refusedScreenSidecar(out), c.now())
		fields := []any{
			"component", "webui", "subsystem", "claude-auth", "flow", flowSetupToken,
			"capture", capture, "readable_copy", sidecar, "capture_error", errText(captureErr),
			"reason", redact(err.Error()),
		}
		fields = append(mintScrapeDiagnosis(out), fields...)
		// Two messages, because one that says "kept" when nothing was kept is the
		// very failure shape that cost a credential: a record asserting the
		// safety net caught something it did not.
		if capture == "" {
			slog.Error("the mint flow failed AND the terminal output could not be kept", fields...)
			return claudeAuthStatus{}, err
		}
		slog.Error("the mint flow failed; the terminal output was kept", fields...)
		// The readable copy is best-effort, and its path comes from the writer
		// rather than being derived here: naming a file that is not there is how
		// a safety net becomes false hope. (Deriving it and calling os.Stat is
		// not enough either -- a directory at that path passes a stat.)
		if sidecar == "" {
			return claudeAuthStatus{}, fmt.Errorf("%w — whatever the CLI printed was kept. Read it at "+
				"/api/v1/claude-auth/setup-token/captures/%s and, if it shows a token, paste that "+
				"into the Long-lived token card; the credential is not lost. (On the leader: %s.)",
				err, filepath.Base(capture), capture)
		}
		// The URL matters more than the paths: the files are on the leader's data
		// volume, and recovering the 2026-10-05 capture took root SSH to the node
		// — which an operator on a phone does not have.
		return claudeAuthStatus{}, fmt.Errorf("%w — whatever the CLI printed was kept. Read it at "+
			"/api/v1/claude-auth/setup-token/captures/%s and, if it shows a token, paste that into "+
			"the Long-lived token card; the credential is not lost. (On the leader: %s, with a "+
			"readable copy at %s.)", err, filepath.Base(capture), capture, sidecar)
	}

	if err := c.promoteStagedSetupToken(staged, stagedPath); err != nil {
		return claudeAuthStatus{}, err
	}
	return c.Status(), nil
}

// mintedTokenOnScreenRE finds a token on a RENDERED row. No terminator is
// required: a row is a finished line of cells, so the run ends where the screen
// says it ends — which is the point of replaying the stream rather than
// pattern-matching it.
var mintedTokenOnScreenRE = regexp.MustCompile(`(` + setupTokenPrefix + `[A-Za-z0-9_-]*)`)

// promoteStagedSetupToken verifies a staged token and makes it the credential
// the fleet authenticates with.
//
// Verification is the only thing that can tell a captured token from one that is
// a few characters short: the renderer gives no signal, and a short token still
// satisfies validateSetupTokenShape, so storing it unverified parks every loop
// on a credential that cannot work. On failure the staged file is LEFT in place
// -- it is the only copy of something the operator consented to once -- and the
// active credential is not touched.
func (c *claudeAuth) promoteStagedSetupToken(rec agent.ClaudeSetupToken, stagedPath string) error {
	if err := c.verifyToken(context.Background(), rec.Token); err != nil {
		slog.Error("a minted setup-token did not verify; it is staged, not active",
			"component", "webui", "subsystem", "claude-auth",
			"staged_at", stagedPath, "reason", redact(err.Error()))
		return fmt.Errorf("the minted token did not verify, so it was NOT made the fleet credential: %w. "+
			"It is saved at %s — the credential is not lost", err, stagedPath)
	}

	c.mu.Lock()
	storeErr := agent.WriteClaudeSetupToken(c.home, rec)
	c.mu.Unlock()
	if storeErr != nil {
		return fmt.Errorf("store the verified setup-token: %w", storeErr)
	}
	// Only now: no copy of a live credential may linger in cleartext outside the
	// credential store. Outside the lock, because this renders every staged file
	// and Status() -- which the SPA polls -- waits on the same mutex.
	clearStagedCopies(c.home, rec.Token, "promoted")
	// No token, and no digest of one, in the log — only what an operator needs
	// to know about the credential the fleet just switched to.
	slog.Info("verified and stored a long-lived claude setup-token", "component", "webui", "subsystem", "claude-auth",
		"expires_at", rec.ExpiresAt.UTC().Format(time.RFC3339), "expires_at_source", rec.ExpiresAtSource)
	return nil
}

// scrapeMintedSetupToken returns the token the CLI printed, or "" when no
// complete one is on screen yet.
//
// It REPLAYS the pty stream onto a screen (vtScreen) and reads the token out of
// a rendered row, because the bytes are not the text. The renderer positions
// words with CHA instead of printing spaces, advances rows with CUD instead of
// newlines, and on a repaint omits any cell whose character already matches the
// screen. So matching the raw stream stops at the token's own colour change,
// and deleting the escapes (stripANSI) joins rows and splices shut the gaps
// where an unchanged cell was never re-sent. Both yield a shape-valid WRONG
// credential, which parks the fleet on something unusable while the real token
// is already unrecoverable — the CLI prints it once. See #1456, and #1457,
// which shipped the stripping version before it was caught.
//
// It must never be given redacted text: redact() turns this exact string into
// "[redacted]". redact() belongs on the error paths — lastLine,
// detectAuthError, ptyTail.
//
// Four conditions, each of which fails CLOSED — returns "" and waits for the
// next poll — rather than guessing:
//
//   - the replay applied every sequence in the stream. One it does not
//     implement could have moved a cell it did not account for.
//   - exactly one distinct candidate is on screen. The screen is a final state,
//     so the token is written once; two different values mean the render is not
//     what the operator saw.
//   - the candidate does not touch the last column, which would mean it may
//     continue on the next row.
//   - the candidate is not on the last written row. The CLI prints two more
//     rows after the token, so a token on the last row may still be mid-write.
//
// That last one is a heuristic, not a proof: the renderer blanks the rows below
// a frame one at a time, so a half-written token row can have stale rows beneath
// it and pass. Verification, not this, is what keeps a short token from becoming
// the fleet credential — these conditions only keep the obvious cases out.
//
// Cell elision, the mechanism that defeats every pattern over the stream, is
// harmless HERE by construction: the renderer omits a cell only when the screen
// already holds that character, so a cell missing from the stream is a cell the
// replay already has right. The first paint of a token row omits nothing (the
// cells were blank), and every repaint can only leave correct cells untouched.
func scrapeMintedSetupToken(raw string) string {
	// NO TEXT SEARCH BEFORE THE RENDER. That gate cost the operator a third
	// minted credential on 2026-10-05.
	//
	// It looked for the prefix in the stream, flattened, before rendering. But
	// the renderer writes the token's cells OUT OF ORDER -- it positions with
	// cursor motion -- so "sk-ant-oat" need not appear contiguously anywhere in
	// the bytes, in any flattening, while the screen shows it perfectly. The
	// capture written on that failure proved it: its rendered sidecar read
	// "sk-ant-oat01-G…", 108 characters, from the same buffer the gate had just
	// declared tokenless.
	//
	// Any cheap pre-filter over the stream has that flaw: the only thing that
	// knows what the screen says is the screen. awaitCode's poll loop throttles
	// instead on the buffer having GROWN, which cannot hide a token, and a render
	// of ptyCols x ptyRows costs ~18ms.
	screen := newVTScreen(ptyCols, ptyRows)
	screen.write(raw)
	if len(screen.unapplied) != 0 {
		return ""
	}
	lines := screen.lines()

	found := ""
	for i, line := range lines {
		for _, m := range mintedTokenOnScreenRE.FindAllStringSubmatchIndex(line, -1) {
			token := line[m[2]:m[3]]
			// Rune count, not byte index: a row of multi-byte characters would
			// otherwise read as wider than the screen and refuse a good token.
			if utf8.RuneCountInString(line[:m[3]]) >= ptyCols || i >= len(lines)-1 {
				return ""
			}
			if found != "" && found != token {
				return ""
			}
			found = token
		}
	}
	return found
}

// mintScrapeDiagnosis describes a token the scrape would not accept, carrying no
// part of it: where the prefix is visible, how long the run is in each form, and
// which of the scrape's conditions failed.
//
// It exists because the alternative is another attempt, and the CLI shows a
// minted token once — so every diagnostic retry costs the operator a real
// year-long credential. Always returns a record: it used to go quiet when it
// recognised no token, which is the one case where the record matters most.
func mintScrapeDiagnosis(raw string) []any {
	normalized := normalizePtyText(raw)
	screen := newVTScreen(ptyCols, ptyRows)
	screen.write(raw)
	lines := screen.lines()

	diag := []any{
		"prefix_in_raw", strings.Contains(raw, setupTokenPrefix),
		"prefix_in_normalized", strings.Contains(normalized, setupTokenPrefix),
		"raw_run_len", tokenRunLen(raw),
		"normalized_run_len", tokenRunLen(normalized),
		"unapplied_sequences", strings.Join(screen.unapplied, ","),
		"screen_rows", len(lines),
	}
	for i, line := range lines {
		m := mintedTokenOnScreenRE.FindStringSubmatchIndex(line)
		if m == nil {
			continue
		}
		return append(diag,
			"screen_run_len", m[3]-m[2],
			"screen_row", i,
			"ends_at_last_column", m[3] >= ptyCols,
			"is_last_row", i >= len(lines)-1)
	}
	return append(diag, "on_screen", false)
}

// tokenRunLen is the length of the token-alphabet run starting at the prefix, or
// 0 when the prefix is not there. Shorter than a token means the form it was
// measured in lost characters; longer means it gained its neighbours.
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
