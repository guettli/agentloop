package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/creack/pty"

	"github.com/guettli/agentloop/internal/agent"
)

// Claude Code (the agent acpx launches for `agent: claude`) authenticates with
// a Claude subscription OAuth token persisted at $HOME/.claude/.credentials.json
// (the `claudeAiOauth` block). agentloop never mints or refreshes that token —
// Claude Code owns it — so when it expires or is revoked every run fails the
// instant it calls the API with `errorKind: authentication_failed` (a JSON-RPC
// 401 in the run's output.json). The operator then has to shell into the pod
// and re-run `claude auth login` by hand.
//
// claudeAuth turns that into a self-service Web UI flow. The reconnect endpoints
// drive the REAL `claude auth login --claudeai` binary under a pty: the binary
// prints an OAuth authorize URL and waits for the user to paste back the
// authorization code. We scrape the URL out of the pty and hand it to the
// browser, take the pasted code back, feed it to the binary's stdin, and
// confirm the credentials file was refreshed. Delegating to the binary (rather
// than re-implementing the PKCE flow in Go) keeps us correct across Claude Code
// updates — the authorize host, scopes and token endpoint have all moved
// between versions.
//
// NB: this flow must drive `auth login` (the subscription sign-in that rewrites
// claudeAiOauth with the full scope set), NOT `setup-token` — the latter mints
// a separate long-lived `sk-ant-oat01` token for CLAUDE_CODE_OAUTH_TOKEN and
// never touches .credentials.json, so THIS flow's success check (which watches
// that file) would appear to hang forever.
//
// That is a constraint on this flow, not an argument against setup-token: it
// needs its own success check and its own delivery path. Both exist — the pty
// mint flow in claudesetuptokenmint.go (which succeeds on a token appearing in
// the pty output, not on a file changing), the paste path and the gate in
// claudesetuptoken.go, and the store, worker delivery and expiry accounting in
// internal/agent/setuptoken.go. See issue #1352. The two pty flows share
// everything up to the pasted code via startFlow/awaitCode below.
//
// Only one flow is ever in flight, of either kind: the daemon is a singleton
// leader writing a single fleet credential, so a second start supersedes the
// first.

// claudeLoginArgs is the subcommand that runs the subscription sign-in flow.
var claudeLoginArgs = []string{"auth", "login", "--claudeai"}

// The two pty flows, named. Both drive a `claude` subcommand that prints an
// authorize URL and waits for a pasted code, and both share the single session
// slot — so the name is what lets a code submitted to the wrong endpoint be
// refused by name instead of being fed to a binary that never issued it. The
// values are the subcommands themselves, because these strings reach the
// operator in that error and in every log line.
const (
	flowLogin      = "auth login"
	flowSetupToken = "setup-token"
)

// ptyCols and ptyRows are the terminal geometry every flow runs under. The CLI
// renders to this size, so the screen replay that reads a credential back out
// must assume exactly the same one: a different width wraps different cells.
const (
	ptyCols = 4000
	ptyRows = 200
)

// claudeAuthURLTimeout bounds how long Start waits for the login flow to print
// its authorize URL before giving up and killing the child.
const claudeAuthURLTimeout = 45 * time.Second

// claudeAuthCodeTimeout bounds how long awaitCode waits for a flow to accept the
// code before giving up. It is the default for claudeAuth.codeTimeout, which
// tests shorten so exercising the deadline does not cost 90 seconds.
const claudeAuthCodeTimeout = 90 * time.Second

// claudeAuthSessionTTL is the maximum lifetime of a started-but-not-completed
// reconnect session before the reaper kills it, so a user who walks away from
// the "paste code" step never leaks a lingering child process.
const claudeAuthSessionTTL = 15 * time.Minute

// claudeAuthExpiringSoonWindow is how far ahead of `refreshTokenExpiresAt` the
// status endpoint starts flagging the session as "expiring soon" so the SPA
// renders a soft-warning banner — a few days is enough for the operator to
// re-auth at a convenient time rather than being paged mid-run (issue #966).
//
// It is measured against the refreshToken's expiry, NOT the accessToken's: the
// accessToken lapses every ~8h and renews itself, so comparing this 7-day window
// against it made ExpiringSoon permanently true and DaysUntilExpiry permanently
// 0 — the banner was always lit and never told the operator anything (#1415).
const claudeAuthExpiringSoonWindow = 7 * 24 * time.Hour

// authorizeURLRE matches the OAuth authorize URL the login flow prints.
// The host/path drift between Claude Code versions (claude.ai/oauth →
// claude.com/cai/oauth), so we key on the stable `oauth/authorize` segment.
//
// The character class excludes every C0 control byte and space, not just
// whitespace/ESC/quotes, because the real binary prints the URL as an OSC-8
// terminal hyperlink and the one byte separating its two copies is BEL. Verified
// by capturing the raw pty output of `claude auth login --claudeai` on
// claude-code 2.1.281 (the worker image's version) and 2.1.287:
//
//	\x1b]8;;<URL>\a<URL>\x1b]8;;\a
//
// The hyperlink's parameter and its visible text are the SAME url, so a class
// that stops only at ESC matched straight through the BEL and returned 931
// characters — two URLs joined by \a, with the second one swallowed into the
// first's `state` parameter. That is not the URL the CLI printed, and it is what
// the status endpoint handed the operator to click. Excluding \x00-\x20 stops the
// match at the BEL and yields the single 465-character URL. No URL can contain a
// control byte, so this cannot truncate a legitimate one.
var authorizeURLRE = regexp.MustCompile(`https://[^\x00-\x20"']*oauth/authorize[^\x00-\x20"']*`)

// claudeAuth manages the single in-flight pty flow — `claude auth login` to
// reconnect the subscription session, or `claude setup-token` to mint a
// long-lived one. The zero value is not usable; call newClaudeAuth.
type claudeAuth struct {
	// binOverride, when set (AGENTLOOP_CLAUDE_BIN), pins the claude binary and
	// skips discovery. Empty falls through to PATH then the npx cache scan.
	binOverride string

	// home is the resolved $HOME whose .claude/ holds the credentials. Read
	// once at construction so tests can point it at a temp dir.
	home string

	// verifyToken proves a captured or pasted token actually works before it
	// becomes the fleet's credential. A func field, like the injectable hooks on
	// loop.Runner: it resolves the CLI and makes one real API request, neither of
	// which a test may do.
	verifyToken func(ctx context.Context, token string) error

	// codeTimeout bounds awaitCode's wait for the flow to accept the pasted
	// code. A field rather than the constant so tests can exercise the deadline
	// path without waiting out the production budget.
	codeTimeout time.Duration

	mu   sync.Mutex
	sess *claudeAuthSession
	now  func() time.Time
}

func newClaudeAuth() *claudeAuth {
	c := &claudeAuth{
		binOverride: os.Getenv("AGENTLOOP_CLAUDE_BIN"),
		home:        os.Getenv("HOME"),
		codeTimeout: claudeAuthCodeTimeout,
		now:         time.Now,
	}
	// The seam is "verify this token", not "verify it with this binary":
	// resolving the CLI is part of verifying, so a stub replaces that too. With
	// resolution outside the hook, every test that stubs verification still
	// needed a `claude` on PATH — which CI does not have, and which is how four
	// paste tests passed locally and failed there.
	c.verifyToken = func(ctx context.Context, token string) error {
		bin, err := c.resolveBin()
		if err != nil {
			return fmt.Errorf("verify the setup-token: %w", err)
		}
		return verifySetupToken(ctx, bin, token)
	}
	return c
}

// claudeAuthSession is one live `claude` flow invocation.
type claudeAuthSession struct {
	cmd     *exec.Cmd
	ptmx    *os.File
	started time.Time
	// flow is which kind of flow this is, one of flowLogin / flowSetupToken.
	// Immutable after construction, so it needs no locking.
	flow string

	mu        sync.Mutex
	submitted bool         // a code has been fed to this session; one is all it gets
	buf       bytes.Buffer // everything read off the pty so far
	url       string       // scraped authorize URL, "" until seen
	urlCh     chan struct{}
	doneCh    chan struct{}
	wait      error  // cmd.Wait result, valid after doneCh closes
	output    string // full pty output, valid after doneCh closes
}

// credentialsPath is $HOME/.claude/.credentials.json — the file Claude Code
// reads its subscription OAuth token from and the login flow rewrites on success.
func (c *claudeAuth) credentialsPath() string {
	return filepath.Join(c.home, ".claude", ".credentials.json")
}

// resolveBin finds the `claude` binary. It prefers an explicit override, then
// PATH, then the newest npx cache copy (the daemon image does not bake claude
// in — acpx fetches it into $HOME/.npm/_npx at runtime). Fails loudly with a
// specific message rather than silently degrading (the daemon's no-silent-
// fallback rule) so the operator knows exactly what to install.
func (c *claudeAuth) resolveBin() (string, error) {
	if c.binOverride != "" {
		if fi, err := os.Stat(c.binOverride); err == nil && !fi.IsDir() {
			return c.binOverride, nil
		}
		return "", fmt.Errorf("AGENTLOOP_CLAUDE_BIN=%q is not an executable file", c.binOverride)
	}
	if p, err := exec.LookPath("claude"); err == nil {
		return p, nil
	}
	// npx cache: $HOME/.npm/_npx/<hash>/node_modules/@anthropic-ai/claude-code/bin/claude*
	glob := filepath.Join(c.home, ".npm", "_npx", "*", "node_modules", "@anthropic-ai", "claude-code", "bin", "claude*")
	matches, _ := filepath.Glob(glob)
	if len(matches) == 0 {
		return "", fmt.Errorf("claude binary not found: not on PATH and no npx cache copy under %s (set AGENTLOOP_CLAUDE_BIN)", filepath.Dir(glob))
	}
	// Newest mtime wins so a version bump's fresh copy is used.
	sort.Slice(matches, func(i, j int) bool {
		fi, ei := os.Stat(matches[i])
		fj, ej := os.Stat(matches[j])
		if ei != nil || ej != nil {
			return matches[i] > matches[j]
		}
		return fi.ModTime().After(fj.ModTime())
	})
	return matches[0], nil
}

// Start launches `claude auth login` under a pty and returns the authorize URL
// it prints. Any prior in-flight session is killed first. The caller must be
// authenticated (enforced by the HTTP handler).
func (c *claudeAuth) Start() (string, error) {
	return c.startFlow(flowLogin, claudeLoginArgs)
}

// startFlow runs one of the `claude` consent subcommands under a pty and returns
// the authorize URL it prints, registering it as the single in-flight session.
// Any prior session is killed first.
//
// This is everything the reconnect and the mint flow have in common, which is
// all of it up to the pasted code: the same binary discovery, the same
// BROWSER=echo, the same winsize, the same URL scrape. What differs is only how
// each decides it succeeded afterwards — see awaitCode's callback.
func (c *claudeAuth) startFlow(flow string, args []string) (string, error) {
	if c.home == "" {
		return "", errors.New("HOME is not set; cannot locate the Claude credentials directory")
	}
	bin, err := c.resolveBin()
	if err != nil {
		return "", err
	}

	c.mu.Lock()
	if c.sess != nil {
		c.sess.kill()
		c.sess = nil
	}
	c.mu.Unlock()

	slog.Info("starting a claude auth flow", "component", "webui", "subsystem", "claude-auth", "flow", flow, "bin", bin, "args", args)
	cmd := exec.Command(bin, args...)
	// BROWSER=echo neutralises the auto-open attempt (we surface the URL in the
	// UI instead); the process prints the URL regardless.
	cmd.Env = append(os.Environ(), "BROWSER=echo")
	ptmx, err := pty.Start(cmd)
	if err != nil {
		return "", fmt.Errorf("start %s %s: %w", bin, strings.Join(args, " "), err)
	}
	// A wide terminal stops the line discipline from wrapping the ~250-char
	// authorize URL across rows, which would otherwise split it with newlines.
	// The same geometry is what the screen replay must use to reproduce what the
	// renderer drew (see vtScreen), so it is named rather than repeated.
	_ = pty.Setsize(ptmx, &pty.Winsize{Rows: ptyRows, Cols: ptyCols})

	sess := &claudeAuthSession{
		cmd:     cmd,
		ptmx:    ptmx,
		started: c.now(),
		flow:    flow,
		urlCh:   make(chan struct{}),
		doneCh:  make(chan struct{}),
	}
	go sess.pump()

	select {
	case <-sess.urlCh:
		sess.mu.Lock()
		url := sess.url
		sess.mu.Unlock()
		c.mu.Lock()
		c.sess = sess
		c.mu.Unlock()
		go c.reap(sess)
		slog.Info("sign-in URL ready, awaiting code", "component", "webui", "subsystem", "claude-auth", "flow", flow, "url_chars", len(url))
		return url, nil
	case <-sess.doneCh:
		detail := redact(lastLine(sess.snapshot()))
		slog.Error("the flow exited before printing a sign-in URL", "component", "webui", "subsystem", "claude-auth", "flow", flow, "detail", detail)
		return "", fmt.Errorf("claude %s exited before printing a sign-in URL: %s", flow, detail)
	case <-time.After(claudeAuthURLTimeout):
		sess.kill()
		slog.Error("timed out waiting for the flow to print a sign-in URL", "component", "webui", "subsystem", "claude-auth", "flow", flow)
		return "", fmt.Errorf("timed out waiting for claude %s to print a sign-in URL", flow)
	}
}

// currentSession returns the in-flight session, but only when it is the flow the
// caller asked for.
//
// Both flows share one session slot, and an authorization code is issued by one
// specific consent screen. Feeding a mint code to the login flow's pty would be
// rejected by Anthropic and surface as "claude rejected the code", blaming the
// operator for a mistake the daemon made — so a mismatch is named as such. The
// message names only the flow that IS running, which is the actionable half.
func (c *claudeAuth) currentSession(flow string) (*claudeAuthSession, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sess == nil {
		return nil, fmt.Errorf("no claude %s flow is in progress — start one first", flow)
	}
	if c.sess.flow != flow {
		return nil, fmt.Errorf("the claude auth flow currently in progress is %q, which did not issue this code — "+
			"start the flow you want and paste the code it asks for", c.sess.flow)
	}
	// One submit per session. The Enter is a separate write (see
	// codeEnterDelay), so two submits racing on one pty interleave two codes
	// into one corrupt string Anthropic can only reject -- blaming the operator
	// for the daemon's race. Reachable, not theoretical: the card can send a
	// second POST while the first is still open.
	c.sess.mu.Lock()
	defer c.sess.mu.Unlock()
	if c.sess.submitted {
		return nil, fmt.Errorf("a code is already being verified for the claude %s flow in progress — "+
			"wait for it to finish, or cancel and start a new flow", flow)
	}
	c.sess.submitted = true
	return c.sess, nil
}

// SubmitCode feeds the pasted authorization code to the in-flight session and
// waits for the login flow to accept it.
//
// Completion is detected by watching the credentials file (the authoritative
// signal — it is exactly what agentloop reads) and the pty output for an error
// banner, NOT by process exit: on a rejected code the real binary prints
// "OAuth error: Invalid code … Press Enter to retry." and keeps running, so
// waiting on exit would block for the full timeout. Either outcome kills the
// child and clears the session so a retry starts from a fresh Start. On success
// `claude auth login` rewrites $HOME/.claude/.credentials.json with a fresh
// claudeAiOauth block, which is what flips credsExpiresAtMS past `pre`.
func (c *claudeAuth) SubmitCode(code string) (claudeAuthStatus, error) {
	sess, err := c.currentSession(flowLogin)
	if err != nil {
		return claudeAuthStatus{}, err
	}

	// The token expiry before submission; success is a strictly-newer expiry
	// (the file rewritten with a fresh login), which is robust even when the
	// old token was still technically valid.
	pre := c.credsExpiresAtMS()
	slog.Info("submitting the authorization code", "component", "webui", "subsystem", "claude-auth", "flow", flowLogin, "code_len", len(code), "prior_token_expiry_ms", pre)

	if err := c.awaitCode(sess, code, func() (bool, error) {
		return c.credsExpiresAtMS() > pre, nil
	}); err != nil {
		return claudeAuthStatus{}, err
	}
	st := c.Status()
	slog.Info("reconnect succeeded", "component", "webui", "subsystem", "claude-auth", "account", st.Account, "valid_until", st.ExpiresAt)
	return st, nil
}

// awaitCode writes the pasted code to the session's pty and polls until the flow
// has succeeded, failed, or run out of time. It kills the child and clears the
// session on every outcome, so a retry always starts from a fresh start.
//
// succeeded is the one part each flow owns, and the two answers differ
// completely: the login flow watches .credentials.json for a newer expiry, while
// the mint flow scrapes the token out of the pty buffer and stores it (so its
// callback has side effects, and returns an error when the CLI printed something
// unusable). A callback error aborts immediately — a flow that has already
// produced a definitive wrong answer must say so, not wait out the deadline.
//
// Completion is deliberately NOT detected by process exit. On a rejected code the
// real binary prints "OAuth error: Invalid code … Press Enter to retry." and keeps
// running, so waiting on exit would block for the full budget; detectAuthError on
// the output is what makes a bad code fail fast.
func (c *claudeAuth) awaitCode(sess *claudeAuthSession, code string, succeeded func() (bool, error)) error {
	if err := submitCodeToPty(sess.ptmx, code); err != nil {
		slog.Error("failed to send the code to the flow", "component", "webui", "subsystem", "claude-auth", "flow", sess.flow,
			"reason", redact(err.Error()))
		c.finish(sess)
		return fmt.Errorf("send the code to claude %s: %w", sess.flow, err)
	}

	// Checked before every wait and once more after the child exits, so a flow
	// that finished between two ticks is still seen as the success it was.
	check := func() (bool, error) {
		ok, err := succeeded()
		if err != nil {
			// The flow ran to completion and produced something unusable -- the
			// mint path's missed-scrape case. It exits here, so without this it
			// is the one failure the tail would still not explain.
			tail := ptyTail(sess.snapshot(), code)
			c.finish(sess)
			slog.Error("the flow finished with an unusable result", "component", "webui", "subsystem", "claude-auth", "flow", sess.flow,
				"reason", redact(err.Error()), "pty_tail", tail)
			return false, err
		}
		if ok {
			c.finish(sess)
			return true, nil
		}
		return false, nil
	}

	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.After(c.codeTimeout)
	for {
		ok, err := check()
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		out := sess.snapshot()
		if msg := detectAuthError(out); msg != "" {
			slog.Error("the flow rejected the code", "component", "webui", "subsystem", "claude-auth", "flow", sess.flow, "detail", msg,
				"pty_tail", ptyTail(out, code))
			c.finish(sess)
			return fmt.Errorf("claude rejected the code: %s", msg)
		}
		select {
		case <-sess.doneCh:
			// Exited on its own — one last check, then report the exit output.
			ok, err := check()
			if err != nil {
				return err
			}
			if ok {
				return nil
			}
			out := sess.snapshot()
			detail := redact(lastLine(out))
			tail := ptyTail(out, code)
			c.finish(sess)
			if detail == "" {
				detail = "the authorization code was not accepted"
			}
			slog.Error("the flow exited without completing", "component", "webui", "subsystem", "claude-auth", "flow", sess.flow, "detail", detail,
				"pty_tail", tail)
			return fmt.Errorf("claude %s did not complete: %s", sess.flow, detail)
		case <-ticker.C:
		case <-deadline:
			tail := ptyTail(sess.snapshot(), code)
			c.finish(sess)
			slog.Error("timed out waiting for the flow to accept the code", "component", "webui", "subsystem", "claude-auth", "flow", sess.flow,
				"waited", c.codeTimeout.String(), "pty_tail", tail)
			return fmt.Errorf("timed out waiting for claude %s to accept the code (check the daemon logs)", sess.flow)
		}
	}
}

// finish kills the child and drops the session — used on every terminal
// outcome of a submit (success, rejection, exit, timeout).
func (c *claudeAuth) finish(sess *claudeAuthSession) {
	sess.kill()
	c.clear(sess)
}

// credsExpiresAtMS returns the current token expiry (ms epoch) from the
// credentials file, or 0 when absent/unreadable/malformed.
func (c *claudeAuth) credsExpiresAtMS() int64 {
	data, err := os.ReadFile(c.credentialsPath())
	if err != nil {
		return 0
	}
	creds := parseClaudeCreds(data)
	if creds == nil {
		return 0
	}
	return creds.ExpiresAt
}

// authErrorRE matches the error banners the login flow prints for a bad code. Kept
// narrow (the exact phrases the binary emits) so a success screen mentioning
// "expire" never trips it — and creds-refresh is checked first regardless.
var authErrorRE = regexp.MustCompile(`(?i)(oauth error|invalid code|invalid authorization|authentication failed|authorization failed)`)

// detectAuthError returns a short, redacted error message when the pty output
// shows the login flow rejected the code, or "" when there is no error yet.
func detectAuthError(out string) string {
	clean := stripANSI(out)
	for _, ln := range strings.Split(clean, "\n") {
		t := strings.TrimSpace(ln)
		if t != "" && authErrorRE.MatchString(t) {
			return redact(t)
		}
	}
	// The retry hint appears on its own line under the (already-matched) error,
	// but if only it survived stripping, surface a concise message.
	if strings.Contains(strings.ToLower(clean), "press enter to retry") {
		return "invalid code — copy the full code and try again"
	}
	return ""
}

// secretRE redacts OAuth tokens and other long opaque strings so they never
// reach logs or client error messages.
var secretRE = regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]+|[A-Za-z0-9_-]{40,}`)

func redact(s string) string {
	return secretRE.ReplaceAllString(s, "[redacted]")
}

// clear drops sess as the current session if it still is.
func (c *claudeAuth) clear(sess *claudeAuthSession) {
	c.mu.Lock()
	if c.sess == sess {
		c.sess = nil
	}
	c.mu.Unlock()
}

// reap kills a session that outlives the TTL without completing.
func (c *claudeAuth) reap(sess *claudeAuthSession) {
	select {
	case <-sess.doneCh:
		return
	case <-time.After(claudeAuthSessionTTL):
		sess.kill()
		c.clear(sess)
	}
}

// pump drains the pty into the session buffer, scraping the authorize URL as
// soon as it appears, then reaps the child. Runs until the child exits (a pty
// read returns an error once the slave side closes).
func (s *claudeAuthSession) pump() {
	buf := make([]byte, 4096)
	for {
		n, err := s.ptmx.Read(buf)
		if n > 0 {
			s.mu.Lock()
			s.buf.Write(buf[:n])
			if s.url == "" {
				if u := authorizeURLRE.Find(s.buf.Bytes()); u != nil {
					s.url = string(u)
					close(s.urlCh)
				}
			}
			s.mu.Unlock()
		}
		if err != nil {
			break
		}
	}
	werr := s.cmd.Wait()
	s.mu.Lock()
	s.wait = werr
	s.output = s.buf.String()
	s.mu.Unlock()
	close(s.doneCh)
}

// snapshot returns everything read off the pty so far.
func (s *claudeAuthSession) snapshot() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// kill terminates the child and closes the pty. Safe to call more than once.
func (s *claudeAuthSession) kill() {
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	if s.ptmx != nil {
		_ = s.ptmx.Close()
	}
}

// claudeAuthStatus is the reconnect/health view of the Claude credentials.
type claudeAuthStatus struct {
	// Connected is true when a credentials file with an OAuth token exists.
	Connected bool `json:"connected"`
	// Expired is true when the credential exists but a human must reconnect:
	// the accessToken is not usable AND no live refreshToken remains to renew it
	// from. A lapsed accessToken alone does NOT set this — Claude Code renews
	// that itself on the next run (#1415) — so this is the state that really
	// makes every run fail with authentication_failed.
	Expired bool `json:"expired"`
	// InProgress is true while a reconnect session is awaiting a pasted code.
	InProgress bool `json:"inProgress"`
	// Account is the signed-in email (from ~/.claude.json), when known.
	Account string `json:"account,omitempty"`
	// SubscriptionType is e.g. "max" / "pro", when known.
	SubscriptionType string `json:"subscriptionType,omitempty"`
	// ExpiresAt is the RFC3339 expiry of the *session* (refreshTokenExpiresAt),
	// when known — the date an operator must reconnect by. It is deliberately not
	// the accessToken's expiry, which lapses every ~8h and renews itself.
	ExpiresAt string `json:"expiresAt,omitempty"`
	// AuthHold is true when at least one loop is parked in an auth-hold
	// cooldown — i.e. real agent runs are failing to authenticate right now.
	//
	// This is the ground truth the file-based fields cannot give us: a revoked
	// token keeps a future expiresAt on disk, so Connected stays true and
	// Expired stays false while every run dies with "agent needs reconnect".
	// That is exactly the state reported in issue #794, where the operator saw
	// the auth error on the issue but got no reconnect banner in the UI.
	AuthHold bool `json:"authHold"`
	// AuthHoldLoops names the parked loops, for the banner's detail line.
	AuthHoldLoops []string `json:"authHoldLoops,omitempty"`
	// AuthHoldError is the sanitized failure a parked run actually reported
	// (the first held loop that carries one), so the banner can quote what
	// happened instead of asserting an unverified "expired / revoked / 401".
	// The classifier does not distinguish those causes, so the copy must not
	// either (issue #1163). Empty when no held loop recorded a detail — e.g. a
	// legacy cooldown file written before the field existed.
	AuthHoldError string `json:"authHoldError,omitempty"`
	// ExpiringSoon is true when the session has not yet lapsed but its expiry
	// (refreshTokenExpiresAt) falls inside claudeAuthExpiringSoonWindow. The SPA
	// uses it to render a low-severity heads-up banner (issue #966) so the
	// operator can reconnect at a convenient time rather than waking up to a
	// stalled queue.
	ExpiringSoon bool `json:"expiringSoon"`
	// DaysUntilExpiry is the whole number of days remaining until the session
	// expires, rounded down. Only set when ExpiringSoon is true, so a healthy
	// session (weeks away) does not clutter the banner with a running countdown.
	DaysUntilExpiry int `json:"daysUntilExpiry,omitempty"`
	// Mode names which credential the fleet authenticates with: "oauth" (the
	// subscription session this page's reconnect flow manages), "setup-token"
	// (an agentloop-managed long-lived token) or "operator-env" (a credential
	// supplied through the worker environment, whose expiry agentloop does not
	// know). Read from agent.ClaudeCredentialHealth so the UI, the run-outcome
	// log and the auth-hold copy cannot disagree (issue #1352).
	Mode string `json:"mode"`
	// MintedAt is when a setup-token was stored (RFC3339), when one is active.
	MintedAt string `json:"mintedAt,omitempty"`
	// ExpiresAtSource says where ExpiresAt came from in setup-token mode:
	// "cli", "operator" or "estimated". The UI must mark an "estimated" date
	// as such — it is a guess from the one-year lifetime, and a token that in
	// fact lapses earlier gives no advance warning at all.
	ExpiresAtSource string `json:"expiresAtSource,omitempty"`
	// SetupTokenEnabled reports whether the experimental setup-token entry
	// points are open on this daemon, so the SPA renders the card only where
	// it would work. See claudeSetupTokenGateEnvVar.
	SetupTokenEnabled bool `json:"setupTokenEnabled"`
}

// Status reads the credentials file and reports the current auth state. It
// never fails: a missing/unreadable file is simply "not connected".
func (c *claudeAuth) Status() claudeAuthStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.statusLocked()
}

// statusLocked is Status with c.mu already held, so the setup-token writers can
// return the resulting status without dropping and retaking the lock (which
// would let a concurrent write report a state neither call made).
func (c *claudeAuth) statusLocked() claudeAuthStatus {
	now := c.now()
	st := claudeAuthStatus{
		InProgress:        c.sess != nil,
		Mode:              agent.ClaudeCredentialHealth(c.home, now).Mode,
		SetupTokenEnabled: claudeSetupTokenEnabled(),
	}

	// In setup-token mode the credential the fleet uses is the long-lived
	// token, so report THAT and not the session file — a .credentials.json
	// sitting unused behind it says nothing about whether runs can
	// authenticate, and reporting its expiry here is how the UI would come to
	// tell the operator to reconnect a flow the fleet is not using.
	if tok, ok := agent.ReadClaudeSetupToken(c.home); ok {
		st.Connected = true
		st.Account = tok.Account
		if st.Account == "" {
			st.Account = readClaudeAccount(c.home)
		}
		st.MintedAt = tok.MintedAt.UTC().Format(time.RFC3339)
		st.ExpiresAt = tok.ExpiresAt.UTC().Format(time.RFC3339)
		st.ExpiresAtSource = tok.ExpiresAtSource
		// Nothing renews a setup-token, so "expired" is simply "past its
		// expiry" — there is no refreshable middle state to exempt.
		st.Expired = !tok.ExpiresAt.After(now)
		if !st.Expired {
			// The 30-day window, not the session's 7: rotating a setup-token
			// needs a browser and a subscription login, so the heads-up has to
			// be long enough to schedule rather than long enough to react.
			if remaining := tok.ExpiresAt.Sub(now); remaining < agent.ClaudeSetupTokenExpiringSoonWindow {
				st.ExpiringSoon = true
				st.DaysUntilExpiry = int(remaining / (24 * time.Hour))
			}
		}
		return st
	}

	data, err := os.ReadFile(c.credentialsPath())
	if err != nil {
		return st
	}
	creds := parseClaudeCreds(data)
	if creds == nil {
		return st
	}
	st.Connected = true
	st.SubscriptionType = creds.SubscriptionType

	// "Expired" means "a human must reconnect", and that is decided by exactly
	// the pair the worker preflight uses, so the banner can never demand a
	// reconnect the fleet does not need. An expired accessToken whose
	// refreshToken is still live is NOT signed out: Claude Code renews it on the
	// next run. Keying this on the ~8h accessToken alone is what lit the red
	// "authentication expired" banner every 8 hours and drove the operator
	// through an interactive re-auth the fleet could have done itself (#1415).
	//
	// A token with expiresAt<=0 and nothing to renew from still reports expired,
	// which is the 2026-08-25 incident behaviour this must not regress: back
	// then Expired stayed false while Connected was true, so the banner never
	// fired while the whole fleet was dead.
	st.Expired = !agent.AuthCredentialsValid(c.home, now) && !agent.AuthCredentialsRefreshable(c.home, now)

	// The expiry an operator can act on is the refreshToken's (the ~24d session),
	// not the accessToken's — the latter lapses every ~8h by design and renews
	// itself. Reporting the accessToken here made ExpiringSoon permanently true
	// and DaysUntilExpiry permanently 0 against the 7-day window, so the
	// heads-up banner was always on and never meant anything (#966, #1415).
	if creds.RefreshTokenExpiresAt > 0 {
		exp := time.UnixMilli(creds.RefreshTokenExpiresAt)
		st.ExpiresAt = exp.UTC().Format(time.RFC3339)
		if !st.Expired {
			if remaining := exp.Sub(now); remaining < claudeAuthExpiringSoonWindow {
				st.ExpiringSoon = true
				st.DaysUntilExpiry = int(remaining / (24 * time.Hour))
			}
		}
	}
	st.Account = readClaudeAccount(c.home)
	return st
}

// claudeCreds is the subset of .credentials.json we read. ExpiresAt is the
// short-lived accessToken (~8h, renewed automatically); RefreshTokenExpiresAt is
// the ~24d session behind it and the only expiry an operator can act on.
type claudeCreds struct {
	ExpiresAt             int64  `json:"expiresAt"`
	RefreshTokenExpiresAt int64  `json:"refreshTokenExpiresAt"`
	SubscriptionType      string `json:"subscriptionType"`
}

// parseClaudeCreds pulls the claudeAiOauth block out of a credentials file,
// returning nil when it is absent or the JSON is malformed.
func parseClaudeCreds(data []byte) *claudeCreds {
	var wrapper struct {
		ClaudeAiOauth *claudeCreds `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal(data, &wrapper); err != nil {
		return nil
	}
	return wrapper.ClaudeAiOauth
}

// readClaudeAccount returns the signed-in email from ~/.claude.json, or "".
func readClaudeAccount(home string) string {
	if home == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(home, ".claude.json"))
	if err != nil {
		return ""
	}
	var cfg struct {
		OauthAccount struct {
			EmailAddress string `json:"emailAddress"`
		} `json:"oauthAccount"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return ""
	}
	return cfg.OauthAccount.EmailAddress
}

// lastLine returns the last non-empty, ANSI-stripped line of s — used to turn a
// wall of terminal output into a short, human error detail.
func lastLine(s string) string {
	clean := stripANSI(s)
	lines := bytes.Split([]byte(clean), []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		t := bytes.TrimSpace(lines[i])
		if len(t) > 0 {
			return string(t)
		}
	}
	return ""
}

// codeEnterDelay separates the code from the Enter that submits it.
//
// This is not defensive padding; it is the difference between the flow working
// and not working at all. The CLI's prompt is a raw-mode TUI, and a chunk that
// ENDS in the CR is swallowed whole: the characters render as asterisks, so the
// screen looks right, but the submit never happens and the flow sits there until
// the deadline printing nothing. That is the prod failure of #1449, twice, and
// why #1445's mint path never worked against the real binary -- its tests drive
// a cooked-mode `sh` script, whose line discipline accepts anything.
//
// Measured against claude-code 2.1.268 under a pty, with a concurrent reader so
// the child never blocks on its own output, using well-formed invalid codes
// ("submitted" = the CLI reached the token exchange and printed its 400):
//
//	code + "\r" in one write      0/7
//	code, then "\r" immediately    0/1
//	code, then "\r" after 300ms    7/7
//
// So the separation is what matters, and the pause is part of it -- an immediate
// second write fails as reliably as one chunk. A first attempt at this fix typed
// the code one character at a time; that also works, but it changed two things
// at once and credited the wrong one. If you touch this, measure against the
// real binary, not the fake.
const codeEnterDelay = 300 * time.Millisecond

// maxAuthCodeLen bounds what may be typed into the pty. An authorization code is
// ~90 characters; the cap exists because the write blocks until the child reads
// it, so a pasted page of HTML would hold the session's single slot with no
// deadline covering it (the code timeout starts after the submit).
const maxAuthCodeLen = 1024

// submitCodeToPty writes the code, waits, then sends the Enter. See
// codeEnterDelay for why the two cannot share a write.
//
// The CR suits either reader the CLI might use: ICRNL turns it into the newline a
// cooked line reader wants, and a raw-mode TUI reads it as Enter.
func submitCodeToPty(w io.Writer, code string) error {
	// Enforced at the handler too (decodeAuthCode); kept here because the
	// invariant is this function's: the write blocks until the child reads it.
	if len(code) > maxAuthCodeLen {
		return fmt.Errorf("code is %d bytes, over the %d-byte limit", len(code), maxAuthCodeLen)
	}
	if err := writeAll(w, code); err != nil {
		return err
	}
	time.Sleep(codeEnterDelay)
	return writeAll(w, "\r")
}

// writeAll fails on a short write rather than dropping the remainder. os.File
// reports one as io.ErrShortWrite itself, but this is declared against
// io.Writer, and half a code is not a code.
func writeAll(w io.Writer, s string) error {
	n, err := io.WriteString(w, s)
	if err != nil {
		return err
	}
	if n != len(s) {
		return fmt.Errorf("%w: wrote %d of %d bytes", io.ErrShortWrite, n, len(s))
	}
	return nil
}

// oauthCodeRE matches the "code#state" authorization code an operator pastes.
//
// How much of it reaches the buffer depends on the prompt. The CLI's field is
// masked, but it renders the last few characters it received, so the buffer
// holds asterisks plus a short SUFFIX: measured at 6 plaintext characters of the
// state half with the current submit (the abandoned per-character attempt left
// 0). A cooked-mode prompt would echo the whole thing, and secretRE would not
// catch that -- "#" is outside its alphabet, so each half of code#state is
// matched alone and a half under 40 characters survives.
//
// So scrubbing covers whole values, their halves, and the fragments of both
// (minScrubFragment), by value and by pattern: the prompt's mode and how much
// it reveals are the CLI's to change, not ours, and #1449's review caught an
// unredeemed code reaching the OTLP sink this way.
var oauthCodeRE = regexp.MustCompile(`[A-Za-z0-9_-]{8,}#[A-Za-z0-9_-]{2,}`)

// wrappedSecretRE matches an sk-ant- secret a pty wrap split across lines. The
// continuation line is pure token alphabet, so it is taken with the match --
// without it secretRE redacts only the first half (it cannot match across the
// newline) and the remainder leaks. It over-redacts a following line that is one
// alphanumeric word; in a failure tail that is the right trade.
var wrappedSecretRE = regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]*(?:\n[A-Za-z0-9_-]+)+`)

// minScrubFragment is the shortest piece of a code worth hiding.
//
// Whole-value replacement is not enough: the masked field renders only the last
// few characters it received, so what lands in the buffer is a short SUFFIX of
// the code, not the code. Measured at exactly 6 characters against the real
// binary, and six is therefore the floor.
//
// Not lower. Scrubbing every 4-character fragment of the code redacts ordinary
// prose that happens to share one — observed turning a tail into "Paste
// [redacted] here if prompted" because the code ended in "code". The tail is
// the only account of a failure, so making it unreadable to hide four
// characters of an already-spent single-use code is the wrong trade.
const minScrubFragment = 6

// scrubCode removes the code awaitCode submitted from terminal output: the whole
// value, each half of code#state, and every prefix and suffix of those down to
// minScrubFragment. The known value goes first and the pattern second because an
// echo can be reflowed, masked or partly overwritten, which a pattern alone
// would then miss.
func scrubCode(out, code string) string {
	code = strings.TrimSpace(code)
	if code == "" {
		return out
	}
	for _, part := range append([]string{code}, strings.Split(code, "#")...) {
		r := []rune(part)
		// Longest first, so the log says "[redacted]" once rather than once per
		// nested fragment.
		for n := len(r); n >= minScrubFragment; n-- {
			out = strings.ReplaceAll(out, string(r[:n]), "[redacted]")
			out = strings.ReplaceAll(out, string(r[len(r)-n:]), "[redacted]")
		}
	}
	return out
}

// ptyTailLines is how many trailing output lines the flow-failure logs carry:
// enough for the prompt plus whatever the CLI answered, few enough to stay one
// readable log record.
const ptyTailLines = 8

// ptyTailMaxRunes caps the joined tail so a flow that scrolled a wall of text
// cannot produce an unreadable record. Measured in runes, not bytes, so the cut
// never splits a multi-byte character the CLI printed.
const ptyTailMaxRunes = 800

// ptyTail renders the last ptyTailLines non-empty lines of terminal output as a
// single ANSI-free, redacted string, oldest first, joined with " | ".
//
// Every terminal outcome of a submit logs it, because the pty buffer is the only
// record of what the CLI actually said: without it a timeout cannot be told
// apart from a rejected code, a second prompt we never answered, or a token that
// printed in a shape the scrape missed. Guessing between those is what #1449
// cost.
//
// The buffer holds two secrets, and each needs its own pass: the minted token
// (secretRE, plus wrappedSecretRE for a wrapped copy) and the submitted
// authorization code, which the pty echoes and secretRE does not match -- hence
// submittedCode, which callers must pass whenever they have it. Scrub before the
// join, because joining with " | " breaks a secret that spans two lines into two
// unmatchable halves; then scrub the joined text again, for an echo the known
// value missed.
func ptyTail(out, submittedCode string) string {
	clean := wrappedSecretRE.ReplaceAllString(scrubCode(stripANSI(out), submittedCode), "[redacted]")
	lines := strings.Split(clean, "\n")
	kept := make([]string, 0, ptyTailLines)
	for i := len(lines) - 1; i >= 0 && len(kept) < ptyTailLines; i-- {
		t := strings.TrimSpace(lines[i])
		if t == "" {
			continue
		}
		kept = append(kept, t)
	}
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	joined := redact(oauthCodeRE.ReplaceAllString(strings.Join(kept, " | "), "[redacted]"))
	r := []rune(joined)
	if len(r) > ptyTailMaxRunes {
		return string(r[len(r)-ptyTailMaxRunes:])
	}
	return joined
}

// ansiSeqPattern is the escape-sequence grammar the CLI's renderer actually
// emits, as one COMPLETE sequence per alternative. Shared with the minted-token
// terminator (claudesetuptokenmint.go) so the two cannot disagree about where a
// sequence ends -- which is the difference between proving the CLI finished
// printing a credential and storing a truncated one.
//
// The private-parameter CSI and two-byte ESC forms are not theoretical. #1449's
// own error message reached the operator as
//
//	claude setup-token did not complete: (B[>4m[<u78[>4m[<u
//
// which is the terminal-restore burst -- ESC ( B, CSI > 4 m (modifyOtherKeys),
// CSI < u (pop keyboard flags), ESC 7 and ESC 8 (save/restore cursor) -- with
// only the ESC bytes removed by the stray-control-byte class below. Captured
// from the real binary, the stream also carries CSI > 0 q (XTVERSION). The
// parameter class is ECMA-48's 0x30-0x3F, which is what those forms use.
//
// ESC # takes a digit (ESC # 8 is DECALN), so it is matched as two bytes: eating
// the "#" alone would leave a digit behind, and a digit is token alphabet.
//
// WIDENING THIS WEAKENS THE CREDENTIAL CHECK. The two consumers pull in opposite
// directions: another alternative removes more garbage for stripANSI, and adds
// another way for a token to look finished. A family added with a lenient tail
// (DCS, APC, PM, SOS are not here yet) would reintroduce the hole #1456 closed.
// The invariant is that no INCOMPLETE sequence may match — asserted by
// TestAnsiSeqPatternRejectsIncompleteSequences — and every new alternative needs
// a case in TestMintedTokenScrapeNeedsATerminator.
const ansiSeqPattern = `\x1b\[[0-9;:<=>?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[()*+][ -~]|\x1b#[0-9]|\x1b[78=><]`

// ansiRE is the grammar above plus the stray control bytes a pty leaves behind.
// Order matters: the complete sequences must be tried before the control class,
// or it eats the lone ESC and leaves the sequence's tail as text.
var ansiRE = regexp.MustCompile(ansiSeqPattern + `|[\r\x00-\x08\x0b\x0c\x0e-\x1f]`)

// stripANSI removes ANSI escape sequences and stray control bytes so error
// details and tests read plain text.
func stripANSI(s string) string {
	return ansiRE.ReplaceAllString(s, "")
}

// --- HTTP handlers -----------------------------------------------------------

// handleClaudeAuthStatus (GET /api/v1/claude-auth) reports the credential
// health so the SPA can show the reconnect banner and page.
func (s *Server) handleClaudeAuthStatus(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticatedPrincipal(r); !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	st := s.claudeAuth.Status()
	// Fold in the loops' observed auth holds. The credentials file can claim a
	// perfectly healthy, unexpired token while every run fails to authenticate
	// against it (issue #794) — the parked loops are the only honest signal
	// that a reconnect is needed, so the banner keys off them too.
	if s.cfg.Data != nil {
		if held := s.cfg.Data.AuthHeldLoops(s.now(), s.claudeAuth.home); len(held) > 0 {
			st.AuthHold = true
			st.AuthHoldLoops = make([]string, len(held))
			for i, h := range held {
				st.AuthHoldLoops[i] = h.Name
				if st.AuthHoldError == "" && h.Detail != "" {
					st.AuthHoldError = h.Detail
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, st)
}

// handleClaudeAuthStart (POST /api/v1/claude-auth/start) launches the login flow
// and returns the authorize URL for the operator to open.
func (s *Server) handleClaudeAuthStart(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticatedPrincipal(r); !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	url, err := s.claudeAuth.Start()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": url})
}

// decodeAuthCode reads the pasted authorization code out of a request body,
// shared by both flows' code endpoints. It writes the error response and returns
// ok=false when the body is unusable.
//
// The decoder's own message is not surfaced: it can quote the offending input,
// and the input here is an OAuth authorization code.
func decodeAuthCode(w http.ResponseWriter, r *http.Request) (string, bool) {
	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		slog.Warn("rejected an authorization code submission", "component", "webui", "subsystem", "claude-auth",
			"path", r.URL.Path, "reason", "request body is not valid JSON")
		writeJSONError(w, http.StatusBadRequest, "request body is not valid JSON")
		return "", false
	}
	code := strings.TrimSpace(req.Code)
	if code == "" {
		slog.Warn("rejected an authorization code submission", "component", "webui", "subsystem", "claude-auth",
			"path", r.URL.Path, "reason", "code is required")
		writeJSONError(w, http.StatusBadRequest, "code is required")
		return "", false
	}
	if len(code) > maxAuthCodeLen {
		slog.Warn("rejected an authorization code submission", "component", "webui", "subsystem", "claude-auth",
			"path", r.URL.Path, "reason", "longer than an authorization code can be", "code_len", len(code))
		writeJSONError(w, http.StatusBadRequest,
			fmt.Sprintf("that is %d characters — an authorization code is about 90. Paste only the code the sign-in page showed you", len(code)))
		return "", false
	}
	return code, true
}

// handleClaudeAuthCode (POST /api/v1/claude-auth/code) submits the pasted
// authorization code and returns the refreshed status on success.
func (s *Server) handleClaudeAuthCode(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticatedPrincipal(r); !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	code, ok := decodeAuthCode(w, r)
	if !ok {
		return
	}
	st, err := s.claudeAuth.SubmitCode(code)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// errText renders an error for a log attribute, redacted, with "" for nil so a
// success and a failure are distinguishable in the same field.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return redact(err.Error())
}
