package webui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/webui/store"
)

// The long-lived `claude setup-token` credential: a second way to authenticate
// the fleet, alongside the subscription OAuth session the reconnect flow in
// claudeauth.go manages (issue #1352).
//
// `claude setup-token` mints an `sk-ant-oat…` token that is valid for a year
// and that Claude Code reads from CLAUDE_CODE_OAUTH_TOKEN. Minting it needs a
// browser and a one-time consent, so it cannot be automated — but it turns
// "reconnect whenever the ~24d session lapses" into "rotate one credential once
// a year". The store, the delivery to workers and the expiry accounting live in
// internal/agent (setuptoken.go); this file is just the operator's way in.
//
// EXPERIMENTAL, and off by default. The entry points below 404 unless the
// daemon sets AGENTLOOP_CLAUDE_SETUP_TOKEN=experimental, and nothing here
// changes the default auth mode: `claude auth login` / .credentials.json
// remains the documented, recommended path. The gate exists because whether
// driving Claude Code under agentloop with a setup-token stays inside the
// subscription's intended use is an open question for the operator to settle,
// and shipping the feature complete-but-dormant keeps that decision theirs. The
// consumption path in internal/agent is deliberately NOT gated: it is driven by
// the token file's presence, and that file can only exist if someone turned this
// gate on and used it.
//
// This file is the PASTE path: `claude setup-token` prints the token to the
// terminal and saves it nowhere, so the operator runs it wherever they have a
// browser and pastes the result here. It shipped first because it needed nothing
// of the daemon but a text field.
//
// It no longer "cannot fail for environmental reasons", and the comment that
// said so was left standing for one commit too long. Since #1456 a paste is
// verified against the live API before it is stored, so this path now needs a
// resolvable `claude` binary and egress just as the mint path does: on a fresh
// Pod, before acpx has fetched the CLI into $HOME/.npm/_npx, an operator holding
// a good token cannot store it. That is the intended trade -- storing an
// unverified token is what parks the fleet, and a paste can lose a character to
// a clipboard as easily as a capture can lose one to a repaint -- but it is a
// weaker guarantee than this file used to make, and claiming otherwise is the
// mistake this feature keeps being bitten by.
//
// Driving the binary under a pty from the daemon (as the reconnect flow does for
// `auth login`) is the other way in and lives in claudesetuptokenmint.go; it is
// better when it works, because the CLI reports the token's real validity and
// the token never passes through a clipboard. Both share the gate and the
// operator check below via setupTokenEntryAllowed.

// claudeSetupTokenGateEnvVar opts the daemon into the experimental setup-token
// entry points. It must equal claudeSetupTokenGateValue exactly — a bare
// non-empty check would let AGENTLOOP_CLAUDE_SETUP_TOKEN=0 enable it, which is
// the opposite of what an operator writing that would mean.
const claudeSetupTokenGateEnvVar = "AGENTLOOP_CLAUDE_SETUP_TOKEN"

// claudeSetupTokenGateValue is the one value that enables the feature. Spelling
// out "experimental" rather than "1" or "on" makes the daemon manifest state
// what the operator is accepting.
const claudeSetupTokenGateValue = "experimental"

// setupTokenRE matches the shape `claude setup-token` emits. Checked before the
// token is stored so an operator who pastes the authorize URL, a shell prompt
// or a truncated copy is told so immediately, rather than discovering it when
// the whole fleet starts failing auth.
var setupTokenRE = regexp.MustCompile(`^` + setupTokenPrefix + `[A-Za-z0-9_-]{20,500}$`)

// setupTokenPrefix is what every minted token starts with: "sk-ant-oat", NOT
// "sk-ant-oat01".
//
// The version digits were assumed when #1445 shipped this feature and never
// checked against a real token. They were not, in the end, what broke the mint:
// a capture recovered on 2026-10-05 shows a real token DOES start
// "sk-ant-oat01-", and the cause was a text search that ran before the screen
// was rendered (see scrapeMintedSetupToken). Matching the way the CLI matches
// is still the right rule -- it does not pin the digits, so neither does this.
//
// Two artifacts in the binary (2.1.268) settle the shape. Its own predicate for
// deciding Bearer-vs-x-api-key is digit-agnostic:
//
//	var VH=(e)=>e.startsWith("sk-ant-oat");HS.isAnthropicOAuthToken=VH;
//
// and its own secret-detector rule shows the structure, including a sibling
// family the CLI refuses locally:
//
//	sk-ant-(?:oat|ort)\d{2}-[\w-]{20,}
//
// So two digits ARE part of a real token's prefix -- what the CLI declines to
// pin is their VALUE, and matching it the way the CLI itself does accepts oat01,
// oat02 and anything later. Nobody here has read a real token; being
// digit-agnostic is what makes that not matter.
//
// Named because both the validator and the rejection log report on it.
const setupTokenPrefix = "sk-ant-oat"

// claudeSetupTokenEnabled reports whether the experimental entry points are
// open on this daemon.
func claudeSetupTokenEnabled() bool {
	return os.Getenv(claudeSetupTokenGateEnvVar) == claudeSetupTokenGateValue
}

// validateSetupTokenShape rejects input that cannot be a `claude setup-token`
// output.
//
// No message echoes the input. A rejected paste is still a secret — the
// operator may have pasted the right token with a stray character, and these
// messages reach the response body, the SPA and any proxy log in front of it.
func validateSetupTokenShape(token string) error {
	if token == "" {
		return errors.New("token is required")
	}
	if strings.ContainsAny(token, " \t\r\n") {
		return errors.New("token must not contain whitespace — paste only the token itself")
	}
	if !strings.HasPrefix(token, setupTokenPrefix) {
		return fmt.Errorf("token does not look like a setup-token: expected it to start with %q. "+
			"Run `claude setup-token` and paste the token it prints, not the sign-in URL or the authorization code",
			setupTokenPrefix)
	}
	if !setupTokenRE.MatchString(token) {
		return errors.New("token does not look like a setup-token: unexpected length or characters after the prefix. " +
			"Copy the whole line `claude setup-token` printed, with nothing around it")
	}
	return nil
}

// pastedTokenShape describes a rejected paste for the log WITHOUT echoing it.
//
// A rejected paste is still a secret (it may be the right token with one stray
// character), so the log gets only the facts that tell the mistakes we have
// actually seen apart: the sign-in URL, the authorization code (which carries
// the "#state" suffix), a copy that wrapped across lines, and a truncated one.
// That is the difference between "the operator pasted the wrong thing" and "the
// daemon is broken" — the question the empty log of #1449 could not answer.
func pastedTokenShape(token string) []any {
	t := strings.TrimSpace(token)
	return []any{
		"token_len", len(t),
		"has_oat_prefix", strings.HasPrefix(t, setupTokenPrefix),
		"has_inner_whitespace", strings.ContainsAny(t, " \t\r\n"),
		"has_hash", strings.Contains(t, "#"),
		"looks_like_url", strings.HasPrefix(t, "http"),
	}
}

// parseSetupTokenExpiry parses the optional expiry an operator typed in, as
// either an RFC3339 timestamp or a plain YYYY-MM-DD date (what Anthropic shows
// them). An empty string yields the zero time, which the store turns into the
// labelled "estimated" one-year expiry.
//
// Strict: an unparseable or already-past date is an error, not a silent
// downgrade to the estimate. The whole value of an operator-supplied date is
// that someone vouched for it, and quietly replacing it with a guess while
// still labelling the record "operator" would make the UI claim a provenance
// the date does not have.
func parseSetupTokenExpiry(raw string, now time.Time) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			if !t.After(now) {
				return time.Time{}, errors.New("the expiry date is in the past; leave it blank to record the estimated one-year expiry instead")
			}
			return t.UTC(), nil
		}
	}
	return time.Time{}, errors.New("could not parse the expiry date; use YYYY-MM-DD (e.g. 2027-01-31) or an RFC3339 timestamp, or leave it blank")
}

// SetSetupToken validates a pasted setup-token and stores it, switching the
// fleet to setup-token mode. expiresAt is the operator-supplied expiry (may be
// empty). The previous token, if any, is replaced atomically by the store's
// temp-file+rename, so an in-flight run either reads the old token or the new
// one and never a truncated file.
func (c *claudeAuth) SetSetupToken(token, expiresAt string) (claudeAuthStatus, error) {
	if c.home == "" {
		return claudeAuthStatus{}, errors.New("HOME is not set; cannot locate the Claude credentials directory")
	}
	token = strings.TrimSpace(token)
	if err := validateSetupTokenShape(token); err != nil {
		return claudeAuthStatus{}, err
	}
	now := c.now()
	exp, err := parseSetupTokenExpiry(expiresAt, now)
	if err != nil {
		return claudeAuthStatus{}, err
	}
	rec, err := agent.NewClaudeSetupToken(token, now, exp, agent.ClaudeSetupTokenSourceOperator)
	if err != nil {
		return claudeAuthStatus{}, err
	}
	rec.Account = readClaudeAccount(c.home)

	// Verified before it becomes the fleet's credential, exactly as a minted one
	// is. A paste can lose a character to a clipboard just as a capture can lose
	// one to a repaint, and the shape check cannot tell either: storing an
	// unusable token parks every loop. The operator still holds this one, so
	// there is nothing to stage — a failure costs them a re-paste, not a
	// credential.
	if err := c.verifyPastedSetupToken(rec.Token); err != nil {
		return claudeAuthStatus{}, err
	}

	// The status is taken under the SAME lock as the store: statusLocked exists
	// so a writer does not drop and retake the mutex, "which would let a
	// concurrent write report a state neither call made" -- and a routed DELETE
	// landing in that window would make a successful paste answer
	// connected:false. The staged sweep still happens outside the lock, below.
	c.mu.Lock()
	storeErr := agent.WriteClaudeSetupToken(c.home, rec)
	var st claudeAuthStatus
	if storeErr == nil {
		st = c.statusLocked()
	}
	c.mu.Unlock()
	if storeErr != nil {
		return claudeAuthStatus{}, fmt.Errorf("store the setup-token: %w", storeErr)
	}
	// A paste of a token recovered from a failed mint's capture leaves staged
	// copies -- the record, the raw .pty, its rendered sidecar -- of what is now
	// live. Drop them: material outside the credential store is only justified
	// while the token is not the credential.
	// Outside the lock: this renders every staged file, and Status() waits on the
	// same mutex.
	clearStagedCopies(c.home, rec.Token, "pasted")
	// Logged without the token, obviously — but also without any derived value
	// an attacker could confirm a guess against. The expiry and its provenance
	// are what an operator needs in the log.
	slog.Info("verified and stored a long-lived claude setup-token", "component", "webui", "subsystem", "claude-auth",
		"expires_at", rec.ExpiresAt.UTC().Format(time.RFC3339), "expires_at_source", rec.ExpiresAtSource)
	return st, nil
}

// verifyPastedSetupToken proves a pasted token works before it is stored. The
// error names what the API said, so an operator who pasted the wrong thing is
// told that rather than discovering it when the fleet stops.
func (c *claudeAuth) verifyPastedSetupToken(token string) error {
	if err := c.verifyToken(context.Background(), token); err != nil {
		slog.Error("a pasted setup-token did not verify; it was not stored", "component", "webui",
			"subsystem", "claude-auth", "reason", redact(err.Error()))
		return fmt.Errorf("that token did not verify, so it was NOT stored: %w", err)
	}
	return nil
}

// RemoveSetupToken deletes the stored setup-token, reverting the fleet to the
// subscription OAuth session in .credentials.json.
func (c *claudeAuth) RemoveSetupToken() (claudeAuthStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := agent.RemoveClaudeSetupToken(c.home); err != nil {
		return claudeAuthStatus{}, fmt.Errorf("remove the setup-token: %w", err)
	}
	slog.Info("removed the long-lived claude setup-token", "component", "webui", "subsystem", "claude-auth")
	return c.statusLocked(), nil
}

// --- HTTP handlers -----------------------------------------------------------

// setupTokenEntryAllowed enforces the two gates every setup-token entry point
// shares — paste, remove, and the pty mint flow in claudesetuptokenmint.go — so
// a new entry point cannot be added with only one of them.
//
// An authenticated operator, and the experimental opt-in. The gate answers 404
// rather than 403 because with it closed the feature genuinely is not part of
// this daemon's surface. It writes the response and returns false when either
// check fails.
func (s *Server) setupTokenEntryAllowed(w http.ResponseWriter, r *http.Request) bool {
	if _, ok := s.authenticatedPrincipal(r); !ok {
		slog.Warn("rejected an unauthenticated setup-token request", "component", "webui", "subsystem", "claude-auth",
			"method", r.Method, "path", r.URL.Path)
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return false
	}
	// act, also for the GET routes: the captures can contain a credential.
	if _, ok := s.requireScope(w, r, store.TokenScopeAct); !ok {
		slog.Warn("rejected a setup-token request without act scope", "component", "webui", "subsystem", "claude-auth",
			"method", r.Method, "path", r.URL.Path)
		return false
	}
	if !claudeSetupTokenEnabled() {
		slog.Warn("rejected a setup-token request: the experimental gate is closed", "component", "webui", "subsystem", "claude-auth",
			"method", r.Method, "path", r.URL.Path, "gate_value", os.Getenv(claudeSetupTokenGateEnvVar))
		writeJSONError(w, http.StatusNotFound, "the long-lived setup-token auth mode is experimental and not enabled on this daemon "+
			"(set "+claudeSetupTokenGateEnvVar+"="+claudeSetupTokenGateValue+" to enable it)")
		return false
	}
	return true
}

// handleClaudeSetupToken routes the experimental setup-token entry points:
// POST stores a pasted token, DELETE removes it.
func (s *Server) handleClaudeSetupToken(w http.ResponseWriter, r *http.Request) {
	if !s.setupTokenEntryAllowed(w, r) {
		return
	}
	switch r.Method {
	case http.MethodDelete:
		st, err := s.claudeAuth.RemoveSetupToken()
		if err != nil {
			slog.Error("failed to remove the stored setup-token", "component", "webui", "subsystem", "claude-auth",
				"reason", redact(err.Error()))
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, st)
	case http.MethodPost:
		var req struct {
			Token     string `json:"token"`
			ExpiresAt string `json:"expiresAt"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			// The decoder's message can quote the offending input, which for
			// this body is the token itself. Report only that the body was not
			// usable JSON.
			slog.Error("rejected a pasted setup-token", "component", "webui", "subsystem", "claude-auth",
				"reason", "request body is not valid JSON")
			writeJSONError(w, http.StatusBadRequest, "request body is not valid JSON")
			return
		}
		st, err := s.claudeAuth.SetSetupToken(req.Token, req.ExpiresAt)
		if err != nil {
			// The shape attrs say what was pasted; the token itself never gets
			// here (pastedTokenShape) and the message never echoes it either
			// (validateSetupTokenShape).
			slog.Error("rejected a pasted setup-token", append(pastedTokenShape(req.Token),
				"component", "webui", "subsystem", "claude-auth",
				"expiry_given", strings.TrimSpace(req.ExpiresAt) != "",
				"reason", redact(err.Error()))...)
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, st)
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// clearStagedCopies removes every staged file holding a token that has just
// become the fleet's credential — the JSON record, a raw .pty capture, its
// rendered sidecar, a .tmp left by a crash. Advisory: the token is already
// stored, so a failure here is logged, not returned.
func clearStagedCopies(home, token, how string) {
	n, err := agent.RemoveStagedSetupTokenFiles(home, func(data []byte) bool {
		return holdsTokenInTerminalOutput(string(data), token)
	})
	if err != nil {
		slog.Warn("could not remove staged copies of a setup-token that is now live",
			"component", "webui", "subsystem", "claude-auth", "how", how, "reason", redact(err.Error()))
		return
	}
	if n == 0 {
		return
	}
	slog.Info("removed staged copies of a setup-token that is now live",
		"component", "webui", "subsystem", "claude-auth", "how", how, "removed", n)
}

// refusedScreenSidecar renders a capture the scrape refused, with a header
// saying so.
//
// The header matters: this is the render the daemon declined to trust, so a
// token read out of it may be subtly wrong. Saying which sequences it could not
// apply tells the operator how much to doubt it — and the paste path verifies
// against the live API anyway, so a wrong token costs a re-paste rather than the
// fleet.
func refusedScreenSidecar(raw string) string {
	screen := newVTScreen(ptyCols, ptyRows)
	screen.write(raw)
	lines := screen.lines()
	if len(lines) == 0 {
		return ""
	}
	header := "# agentloop: the screen below is a RENDER OF A CAPTURE THE DAEMON REFUSED.\n" +
		"# A token read from it may be wrong; paste it into the Long-lived token card,\n" +
		"# which verifies it against the API before storing it.\n"
	if len(screen.unapplied) > 0 {
		header += "# sequences this render could not apply: " + strings.Join(screen.unapplied, ", ") + "\n"
	}
	return header + "#\n" + strings.Join(lines, "\n") + "\n"
}

// holdsTokenInTerminalOutput reports whether content carries token in any layout
// a terminal might have written it.
//
// A contiguous match is not enough, and three fixes to this leak missed why: a
// raw capture holds the token split by the CLI's own colour change, so the bytes
// never spell it out — and dropping only non-alphabet characters leaves the
// DIGITS from inside those escapes ("\x1b[39m\x1b[38;5;246m" becomes
// "39m385246m") wedged between the halves. The escape sequences have to go as
// sequences, which is what normalizePtyText does: strip ANSI, then strip
// whitespace, which also rejoins a token the renderer wrapped across rows.
//
// Two layouts would still defeat it, neither reachable: a foreign printable byte
// wedged mid-token (the renderer writes a styled run into consecutive cells, so
// it cannot), and a DCS or APC sequence mid-token, whose payload ansiSeqPattern
// deliberately does not strip -- those arrive only as a terminal's REPLY to a
// query, and the daemon's pty has no responder (which is why the tmux oracle
// needs `stty -echo` and the daemon does not).
func holdsTokenInTerminalOutput(content, token string) bool {
	if strings.Contains(content, token) {
		return true
	}
	if strings.Contains(normalizePtyText(content), token) {
		return true
	}
	// And the render, because a flat search over terminal output cannot see a
	// token the renderer wrote out of order with cursor motion. That is not
	// hypothetical: the capture of the 2026-10-05 mint held the credential in
	// exactly that form, so this function reported "no token" and the raw .pty
	// holding a now-live credential survived cleanup. The screen is the only
	// thing that knows what the screen says.
	screen := newVTScreen(ptyCols, ptyRows)
	screen.write(content)
	for _, line := range screen.lines() {
		if strings.Contains(line, token) {
			return true
		}
	}
	return false
}
