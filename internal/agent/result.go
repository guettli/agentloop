package agent

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Result is the outcome of an agent run, parsed from acpx --format json output
// (raw ACP JSON-RPC messages, one per line).
type Result struct {
	// Success is true when the stream ended with a result and no error.
	Success bool

	// StopReason is the terminal stop reason (e.g. "end_turn"), if any.
	StopReason string

	// ErrorMessage is set when the stream contained a JSON-RPC error.
	ErrorMessage string

	// ErrorKind is the classified error kind from JSON-RPC error.data.errorKind.
	ErrorKind string

	// Text is the concatenated assistant message text (the comment body),
	// with any trailing route marker stripped.
	Text string

	// Route is the token the agent emitted in a trailing
	// "<!-- loop-route: <token> -->" marker, or empty if no marker was found.
	// The loop runner maps this token through the prompt's Routes map to pick
	// the issue's next label (falling back to OutputLabel when unset).
	Route string

	// Crashed reports that the stream looks truncated: at least one JSON-RPC
	// message was parsed, but no terminal session/prompt result (stopReason)
	// and no error message was produced. This is the signature of the agent
	// process dying mid-run (host reboot, OOM, kill -9). Distinct from a clean
	// failure (ErrorMessage set) and from a stream that produced no JSON at
	// all (empty output / agent never started — both stay Success=false but
	// Crashed=false). The loop runner uses it to decide whether to relaunch
	// the run against the same acpx session.
	Crashed bool

	// InputTokens is the number of input tokens consumed by the agent.
	InputTokens int

	// OutputTokens is the number of output tokens consumed by the agent.
	OutputTokens int
}

// routeMarker matches "<!-- loop-route: TOKEN -->" with surrounding whitespace.
// The token allows letters, digits, hyphen and underscore — enough for keys
// like "code-ready" or "needs_design" while ruling out anything that could be
// mistaken for prose.
var routeMarker = regexp.MustCompile(`(?s)\s*<!--\s*loop-route:\s*([A-Za-z0-9_-]+)\s*-->\s*$`)

// taskUpdateMarker matches the leading "[Task Update]" header that the agy
// wrapper prepends to every subprocess transcript it streams as an
// agent_message_chunk (issue #576). agy narrates background-task stdout/stderr
// as plain prose instead of emitting ACP tool_call notifications, so without
// this match those transcripts would be concatenated with the agent's final
// answer and survive into Result.Text. Treating the chunk as a tool-call
// boundary drops the narration just like the existing tool_call reset does.
var taskUpdateMarker = regexp.MustCompile(`^\s*(<strong>)?\[Task Update\]`)

// rpcMsg is the subset of an ACP JSON-RPC message we care about.
//
// A session/update notification nests the discriminated update under
// params.update (params = {sessionId, update: {sessionUpdate, content, ...}}),
// not directly under params — confirmed against acpx 0.10.0 /
// claude-agent-acp 0.36.1 output.
type rpcMsg struct {
	Method string `json:"method"`
	Params struct {
		Update struct {
			SessionUpdate string `json:"sessionUpdate"`
			Content       struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"update"`
	} `json:"params"`
	Result *struct {
		StopReason string `json:"stopReason"`
		Usage      *struct {
			InputTokens  int `json:"inputTokens"`
			OutputTokens int `json:"outputTokens"`
		} `json:"usage"`
	} `json:"result"`
	Error *struct {
		Message string `json:"message"`
		Data    *struct {
			ErrorKind string `json:"errorKind"`
		} `json:"data"`
	} `json:"error"`
}

// ParseResult parses acpx --format json NDJSON output. A truncated or
// result-less stream (e.g. the agent crashed) yields Success=false.
//
// Text holds only the agent's *final* message: the run of agent_message_chunk
// text that follows the last tool call. The agent narrates as it works
// ("running checks..." → tool call → "checks pass, opening PR..." → tool call
// → final summary), and only the wrap-up summary belongs in the issue comment
// (issue #19). For streams without any tool calls (e.g. a planning run that
// only writes prose) the full concatenation is kept.
func ParseResult(data []byte) Result {
	var (
		res       Result
		text      strings.Builder
		sawResult bool
		sawJSON   bool
	)
	sc := bufio.NewScanner(bytes.NewReader(data))
	// ACP messages (especially agent_message_chunk) can be large.
	sc.Buffer(make([]byte, 0, 64*1024), 32*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var m rpcMsg
		if err := json.Unmarshal(line, &m); err != nil {
			// A non-JSON line means a truncated/garbled stream; it cannot
			// contribute a result, so the run is treated as unsuccessful.
			continue
		}
		sawJSON = true
		if m.Method == "session/update" {
			switch m.Params.Update.SessionUpdate {
			case "agent_message_chunk":
				if m.Params.Update.Content.Type == "text" {
					chunk := m.Params.Update.Content.Text
					if taskUpdateMarker.MatchString(chunk) {
						// agy emits subprocess transcripts as prose chunks
						// led by "[Task Update]" instead of ACP tool_call
						// notifications. Treat them as a tool-call boundary
						// so narration is dropped before the final answer
						// is collected (issue #576).
						if text.Len() > 0 {
							text.Reset()
						}
						break
					}
					text.WriteString(chunk)
				}
			case "tool_call", "tool_call_update":
				// A tool call after some narration means the accumulated
				// text was an interim "working on it" message, not the
				// final summary. Drop it so only chunks following the last
				// tool call survive. Consecutive tool calls with no text
				// between them are a no-op.
				if text.Len() > 0 {
					text.Reset()
				}
			}
		}
		// Only the terminal session/prompt result counts as success. The
		// initialize (id:0) and session/new (id:1) responses also carry a
		// top-level `result`, but only the prompt result carries a stopReason
		// (e.g. "end_turn"). Keying on a non-empty stopReason avoids reporting a
		// run that crashed after session setup but before the prompt finished as
		// successful. See issue #2.
		if m.Result != nil && m.Result.StopReason != "" {
			sawResult = true
			res.StopReason = m.Result.StopReason
			if m.Result.Usage != nil {
				res.InputTokens = m.Result.Usage.InputTokens
				res.OutputTokens = m.Result.Usage.OutputTokens
			}
		}
		if m.Error != nil {
			res.ErrorMessage = m.Error.Message
			if m.Error.Data != nil {
				res.ErrorKind = m.Error.Data.ErrorKind
			}
			if res.ErrorKind == "rate_limit" {
				if email := getClaudeAccount(); email != "" {
					res.ErrorMessage = res.ErrorMessage + " (account: " + email + ")"
				}
			}
		}
	}
	res.Text = strings.TrimSpace(text.String())
	if m := routeMarker.FindStringSubmatchIndex(res.Text); m != nil {
		res.Route = res.Text[m[2]:m[3]]
		res.Text = strings.TrimRight(res.Text[:m[0]], " \t\r\n")
	}
	// A terminal result alone is not enough: an agent (or a wrapper such as the
	// retired agy) can return a clean end_turn that carries no assistant message
	// and consumes 0 output tokens — a hollow run that did no real work. Counting
	// it as success advanced the label and published an empty managed block
	// (issue #590). Require some evidence the agent actually produced output:
	// a non-empty final message, or a non-zero output-token count (acpx reports
	// usage on the prompt result, so a genuine run always trips one of these).
	res.Success = sawResult && res.ErrorMessage == "" && (res.Text != "" || res.OutputTokens > 0)
	// "Crashed" = some JSON was produced but the stream never reached a
	// terminal state (no stopReason, no error). An empty stream (no JSON at
	// all) is not Crashed: the agent never started, so there is no session to
	// resume — the loop runner must escalate instead of relaunching.
	res.Crashed = sawJSON && !sawResult && res.ErrorMessage == ""
	return res
}

// rateLimitResetRE matches the "resets <H>(:MM)? (am|pm) (UTC)" tail of an
// Anthropic quota error like "Internal error: You've hit your limit · resets
// 9am (UTC)" / "resets 10:30pm (UTC)". The "(UTC)" suffix is required: Claude
// renders the reset time in the caller's local zone by default and only marks
// it (UTC) when acpx asks for UTC, so without it we cannot trust the value.
var rateLimitResetRE = regexp.MustCompile(`(?i)resets\s+(\d{1,2})(?::(\d{2}))?\s*(am|pm)\s*\(UTC\)`)

// RateLimitReset returns the next UTC time named by an Anthropic quota error
// like "You've hit your limit · resets 9am (UTC)" / "resets 10:30pm (UTC)".
// ok=false when msg does not match. When the named clock time is at or before
// now (in UTC), it rolls forward by 24h so the caller never schedules a wait
// in the past.
func RateLimitReset(msg string, now time.Time) (time.Time, bool) {
	m := rateLimitResetRE.FindStringSubmatch(msg)
	if m == nil {
		return time.Time{}, false
	}
	hour, err := strconv.Atoi(m[1])
	if err != nil || hour < 1 || hour > 12 {
		return time.Time{}, false
	}
	minute := 0
	if m[2] != "" {
		minute, err = strconv.Atoi(m[2])
		if err != nil || minute < 0 || minute > 59 {
			return time.Time{}, false
		}
	}
	switch strings.ToLower(m[3]) {
	case "am":
		if hour == 12 {
			hour = 0
		}
	case "pm":
		if hour != 12 {
			hour += 12
		}
	default:
		return time.Time{}, false
	}
	nowUTC := now.UTC()
	reset := time.Date(nowUTC.Year(), nowUTC.Month(), nowUTC.Day(), hour, minute, 0, 0, time.UTC)
	if !reset.After(nowUTC) {
		reset = reset.Add(24 * time.Hour)
	}
	return reset, true
}

// transientErrorRE matches agent error messages that signal a transient
// infrastructure / API hiccup rather than a genuine, repeatable failure:
// idle-stream timeouts, dropped connections, upstream overload, and the
// 5xx-family gateway errors. A run that fails this way is worth relaunching
// against the same acpx session — a fresh attempt usually succeeds — whereas a
// clean error with a substantive message (e.g. a tool error) would just hit
// the same wall on retry and must escalate to a human. Rate-limit / quota
// errors are matched separately (see RateLimitReset) and are not included here.
// Auth failures (a real 401 / authentication_failed) are matched by AuthError
// and must not appear here: a retry against the same session cannot recover
// from a revoked or expired subscription token — the whole fleet is blocked
// until an operator re-authenticates, so it is a global pause rather than a
// per-run retry (issue #733).
//
// "Session queue owner failed to start" is retried here, but not because it is
// truly transient — it is emphatically NOT an auth failure (see authErrorRE
// for the history there), and it is emphatically NOT the shape it took on
// 2026-07-12/13. That outage was deterministic: the worker Pod mounted a
// root-owned emptyDir directly at $HOME/.acpx/queues, so acpx's uid-1000
// ensureQueueDir chmod hit EPERM and the queue-owner process died silently on
// every single run for ~15 hours across the fleet. No retry ever succeeded.
// That class is now fixed at the mount (see internal/k8s.isolateAcpxQueueDir
// and issue #814) and caught at the worker preflight (issue #816) with a
// message that names the cause outright, before acpx is even invoked.
//
// What remains matched by this substring is a hypothesised startup race we
// have never observed in production: acpx spawns the queue-owner detached with
// stdio:"ignore" and polls ~6s for it to take its lease, and if the owner
// really is just slow to bind its socket a fresh attempt against the same
// session should succeed. A blind retry is a defensible response to that
// hypothetical — removing this clause would send a genuine flake straight to
// NeedSupervisor — but the justification is "if the race ever materialises,
// retry is cheap"; it is not "we know this to be transient".
//
// The upstream fix (https://github.com/openclaw/acpx/pull/444, tracked as our
// issue #804) surfaces the owner's failure cause so we can classify precisely
// instead of matching on the wrapper string; this clause goes away then.
var transientErrorRE = regexp.MustCompile(`(?i)stream idle timeout|partial response|overloaded|connection (error|reset|closed|refused)|i/o timeout|\btimed? ?out\b|\btimeout\b|service unavailable|bad gateway|gateway time-?out|temporarily unavailable|deadline exceeded|broken pipe|unexpected eof|\beof\b|\b50[234]\b|\b529\b|session queue owner failed to start`)

// TransientError reports whether msg looks like a transient infrastructure or
// API error that is worth retrying (vs. a genuine failure that should escalate).
// An empty message is not transient — callers classify a result-less stream
// (a crash) separately via Result.Crashed. Auth failures are not transient in
// this sense (see AuthError).
func TransientError(msg string) bool {
	if msg == "" {
		return false
	}
	return transientErrorRE.MatchString(msg)
}

// authErrorRE matches agent error messages that signal the Claude subscription
// token has expired or been revoked. When the fleet-wide credential is bad
// every in-flight run fails at the API boundary with a 401, so this is a
// global operator-fixable condition rather than a per-issue failure — the
// loop runner parks in cooldown (see setCooldown) and waits for a re-auth
// instead of burning per-issue restart budgets and escalating to
// NeedSupervisor (issue #733).
//
// Matched signatures:
//   - "Failed to authenticate. API Error: 401 …" (the acpx wrapper's
//     wrapper around a Claude 401 — the primary signature observed in
//     production).
//   - "401 Invalid authentication credentials" (raw upstream body).
//   - "invalid api key|token|credentials" (older / bare-Claude error text).
//   - "authentication_failed" (acpx's classified errorKind).
//
// DO NOT add "needs reconnect" back (issue #801). It reads like an auth error
// and it is not one. acpx prints a cosmetic session banner on stderr before
// every prompt:
//
//	[acpx] session <name> (<uuid>) · <cwd> · agent needs reconnect
//
// The trailing field is acpx's SessionConnectionStatus, which is only ever
// "connected" or "needs reconnect", and it means nothing more than "no queue
// owner process is running for this session yet" — acpx then starts one on
// demand. agentloop runs acpx once per issue in a fresh worker Pod, so there
// is never a live queue owner and the banner says "needs reconnect" on 100%
// of runs, including the ones that succeed.
//
// Matching it here meant that ANY startup failure (whose ErrorMessage is the
// generic "Session queue owner failed to start" wrapper) was read off the
// stderr tail as a Claude auth failure, parking every loop fleet-wide on a
// perfectly healthy credential and telling the operator to re-authenticate.
// Re-authenticating then released the hold (it changes the credentials
// fingerprint), the loop redispatched, hit the same runtime failure, and
// re-parked — so the one remedy the UI offered kept the loop churning.
//
// Upstream fix (pending): https://github.com/openclaw/acpx/pull/444 renames the
// status to "agent starting".
//
// That PR does NOT make this exclusion removable, and it never will. Two
// reasons: older acpx builds still print the old wording, and matching it was
// wrong on its own terms — a session-connection status is not an auth signal,
// whatever it is called. Keep the negative match here permanently; the upstream
// rename only stops the string being alarming in logs.
var authErrorRE = regexp.MustCompile(`(?i)failed to authenticate|\b401\b[^\n]*(invalid|unauthorized|authentication|credentials|token|api key)|invalid[^\n]*(api key|token|authentication credentials|oauth)|authentication_failed`)

// AuthError reports whether msg looks like a Claude re-auth failure. An empty
// message is not an auth error — callers classify a result-less stream (a
// crash) separately via Result.Crashed.
func AuthError(msg string) bool {
	if msg == "" {
		return false
	}
	return authErrorRE.MatchString(msg)
}

// AuthErrorLine returns the first line of s that looks like a Claude re-auth
// failure, or "" when none does. It lets a caller that found the signature in
// a multi-line blob (an agent stderr tail) quote the one line that matched
// instead of the whole blob.
func AuthErrorLine(s string) string {
	if s == "" {
		return ""
	}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if AuthError(line) {
			return line
		}
	}
	return ""
}

// IsAuthError reports whether the result represents a Claude auth failure.
// It checks the classified errorKind first (newer acpx builds surface
// "authentication_failed" explicitly) and falls back to a text match on
// ErrorMessage for older builds where only the message text is populated.
//
// Callers holding the run directory also scan the agent's stderr tail via
// AuthErrorLine (loop.authFailure), which still earns its keep: an agent that
// dies before writing output.json can leave a real "Failed to authenticate" on
// stderr and nowhere else. What that scan must NOT do is treat acpx's "agent
// needs reconnect" session banner as an auth signal — that is what #787 did,
// and it is why a healthy credential parked the fleet (see authErrorRE and
// issue #801).
func IsAuthError(res Result) bool {
	if strings.EqualFold(res.ErrorKind, "authentication_failed") {
		return true
	}
	return AuthError(res.ErrorMessage)
}

// ReadResult reads and parses runDir/OutputFile.
func ReadResult(runDir string) (Result, error) {
	data, err := os.ReadFile(filepath.Join(runDir, OutputFile))
	if err != nil {
		return Result{}, err
	}
	return ParseResult(data), nil
}

func getClaudeAccount() string {
	home := os.Getenv("HOME")
	if home == "" {
		return ""
	}
	path := filepath.Join(home, ".claude.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var config struct {
		OauthAccount struct {
			EmailAddress string `json:"emailAddress"`
		} `json:"oauthAccount"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return ""
	}
	return config.OauthAccount.EmailAddress
}

// IsRateLimit reports whether the result represents a rate or quota limit error.
func IsRateLimit(res Result) bool {
	if res.ErrorKind == "rate_limit" {
		return true
	}
	_, ok := RateLimitReset(res.ErrorMessage, time.Now())
	return ok
}

// AuthCredentialsValid reports whether the Claude subscription OAuth token at
// $HOME/.claude/.credentials.json exists and its expiresAt is strictly after
// now. It never fails: a missing / unreadable / malformed credentials file is
// simply "not valid".
//
// An unexpired expiresAt does NOT mean the token works: a token revoked
// server-side keeps its future expiry on disk while every run fails with a
// genuine 401. So this is a necessary but not sufficient condition for
// releasing an auth hold — see CredentialsFingerprint.
//
// Historical note (#794, corrected by #801): the "unexpired but rejected"
// state was originally diagnosed from runs failing with "agent needs
// reconnect". That was a misreading — the token was fine and the message was
// acpx's cosmetic session banner (see authErrorRE). Server-side revocation is
// still real and still possible, so the fingerprint rule below stays; only the
// evidence that motivated it was wrong.
func AuthCredentialsValid(home string, now time.Time) bool {
	creds := readCredentials(home)
	if creds == nil || creds.ExpiresAt <= 0 {
		return false
	}
	return time.UnixMilli(creds.ExpiresAt).After(now)
}

// CredentialsFingerprint returns a short, stable digest of the Claude OAuth
// token currently on disk, or "" when there is none.
//
// It is the loop's answer to "have the credentials actually changed?", which
// is the only trustworthy signal that an operator re-authenticated. The token
// text itself is never stored — only this digest — so an auth hold recorded
// against a bad token can be compared with what is on disk later without
// keeping a secret in the state file.
func CredentialsFingerprint(home string) string {
	creds := readCredentials(home)
	if creds == nil || creds.AccessToken == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(creds.AccessToken))
	return hex.EncodeToString(sum[:8])
}

// credentials is the subset of .credentials.json the loop reads.
type credentials struct {
	AccessToken string `json:"accessToken"`
	ExpiresAt   int64  `json:"expiresAt"`
}

// readCredentials parses $HOME/.claude/.credentials.json, returning nil when
// it is absent, unreadable or malformed.
func readCredentials(home string) *credentials {
	if home == "" {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(home, ".claude", ".credentials.json"))
	if err != nil {
		return nil
	}
	var wrapper struct {
		ClaudeAiOauth *credentials `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal(data, &wrapper); err != nil {
		return nil
	}
	return wrapper.ClaudeAiOauth
}
