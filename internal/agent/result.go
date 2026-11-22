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
	"sync"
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

	// CachedReadTokens is the number of prompt-cache-read tokens acpx reports
	// on the terminal prompt result. The Anthropic API bills these at ~10% of
	// a regular input token, so a session that walks a large repo through the
	// cache can look cheap despite reading many megabytes — this is the
	// number that explains why (issue #809).
	CachedReadTokens int

	// CachedWriteTokens is the number of prompt-cache-write tokens acpx
	// reports on the terminal prompt result. Cache writes are billed at ~125%
	// of a regular input token, so this is what pays for the cache the read
	// side benefits from.
	CachedWriteTokens int

	// TotalTokens is the sum acpx reports on the terminal prompt result. It
	// matches inputTokens + outputTokens + cachedReadTokens + cachedWriteTokens
	// for the streams we have seen; we surface acpx's number verbatim rather
	// than recompute it so a future breakdown field (e.g. thoughtTokens) is
	// still counted without a code change here.
	TotalTokens int

	// ContextUsed is the last "used" value from a session/update
	// usage_update, i.e. how many context-window tokens the session had
	// consumed at the end of the run. Zero when the stream carried no
	// usage_update (older acpx builds or a stream that stopped before the
	// first tick).
	ContextUsed int

	// ContextSize is the last "size" value from a session/update usage_update,
	// i.e. the context-window capacity acpx reported for the session. Zero
	// when no usage_update was seen.
	ContextSize int

	// CostUSD is the last "cost.amount" value from a session/update
	// usage_update whose currency was "USD" — acpx currently emits a cost
	// only on the final usage_update of some runs, so this is often zero
	// even on a genuine run. A non-USD currency is dropped rather than
	// silently converted.
	CostUSD float64

	// Model is the effective model id the session bound to, read from the
	// ACP session/new response's model-state (models.currentModelId) — or,
	// for adapters that repeat it, from a `_meta` model hint on any message.
	// This is the model that *produced* the run, distinct from the --model
	// the loop requested via acpx-config: acpx may fall back to a different
	// model, and a resumed session keeps whichever model it first bound to,
	// so the requested config is not a reliable record of what actually ran
	// (issue #975). The model-state is emitted at the very start of the
	// stream (right after initialize), so it is captured even for a run that
	// is later killed at the agent timeout. Empty when the stream carried no
	// model id — recording nothing is preferred over recording a wrong one.
	Model string
}

// routeMarker matches "<!-- loop-route: TOKEN -->" with surrounding whitespace.
// The token allows letters, digits, hyphen and underscore — enough for keys
// like "code-ready" or "needs_design" while ruling out anything that could be
// mistaken for prose.
var routeMarker = regexp.MustCompile(`(?s)\s*<!--\s*loop-route:\s*([A-Za-z0-9_-]+)\s*-->\s*$`)

// ownLineRouteMarker matches a whole line that is nothing but a route marker,
// starting in column 0 (so neither an indented code line nor a quoted diff
// context line " <!-- …" counts) with no newline inside. See OwnLineRoute.
var ownLineRouteMarker = regexp.MustCompile(`^<!--[ \t]*loop-route:[ \t]*([A-Za-z0-9_-]+)[ \t]*-->[ \t]*$`)

// OwnLineRoute is the review-lane fallback for a final message whose marker is
// not at the very end (issue #1572): a gemini review put
// "<!-- loop-route: changes-requested -->" on its own line and wrote the
// numbered findings below it, so ParseResult's end-anchored match found no
// verdict and the loop escalated a clear review to a human.
//
// It returns the token and the text with that line removed only when the
// message holds exactly one own-line marker outside fenced (``` / ~~~) code
// blocks; zero or several (an echoed route list, an undecided review) yield
// "". It is deliberately NOT applied by ParseResult: for most prompts "no
// marker" is itself a meaningful default (the CI gate for code, a human for
// triage), and a marker quoted mid-text must keep meaning nothing there. The
// caller limits it to review prompts and checks the token is a declared route.
func OwnLineRoute(text string) (route, rest string) {
	lines := strings.Split(text, "\n")
	fence := "" // the opening fence run, e.g. "```" or "~~~~"
	hit := -1
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if fence != "" {
			// CommonMark: only a line of the same fence char, at least as
			// long and with nothing after it, closes the block.
			if strings.HasPrefix(t, fence) && strings.Trim(t, fence[:1]) == "" {
				fence = ""
			}
			continue
		}
		if run := fenceRun(t); run != "" {
			fence = run
			continue
		}
		m := ownLineRouteMarker.FindStringSubmatch(strings.TrimRight(l, "\r"))
		if m == nil {
			continue
		}
		if hit >= 0 {
			return "", text
		}
		hit, route = i, m[1]
	}
	if hit < 0 {
		return "", text
	}
	out := append(append([]string(nil), lines[:hit]...), lines[hit+1:]...)
	return route, strings.TrimSpace(strings.Join(out, "\n"))
}

// fenceRun returns the leading run of three or more backticks or tildes that
// opens a fenced code block, or "".
func fenceRun(t string) string {
	if len(t) < 3 || (t[0] != '`' && t[0] != '~') {
		return ""
	}
	n := 0
	for n < len(t) && t[n] == t[0] {
		n++
	}
	if n < 3 {
		return ""
	}
	return t[:n]
}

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
//
// The usage payload appears in two places and they mean different things:
//
//   - session/prompt result.usage — terminal totals for the prompt turn,
//     including the cache-read / cache-write / total-token breakdown acpx
//     started reporting in 0.12 (issue #809). Authoritative.
//   - session/update sessionUpdate="usage_update" — a running notification
//     that acpx (via runtime.js normalise) accepts a breakdown from, but
//     which claude-agent-acp 0.36.1 currently emits with only {used, size}
//     and an optional {cost:{amount,currency}} on the final tick. We accept
//     the breakdown aliases anyway so a future adapter that populates them
//     lights up without a code change here. The token-breakdown fields on
//     the terminal result win when both are present; usage_update is the
//     only source for the context-window position and the cost amount.
type rpcMsg struct {
	Method string `json:"method"`
	Params struct {
		Update updateEnvelope `json:"update"`
	} `json:"params"`
	Result *struct {
		StopReason string          `json:"stopReason"`
		Usage      *usageBreakdown `json:"usage"`
		// Models is the ACP SessionModelState carried on the session/new
		// response: the id of the model the session actually bound to. The
		// authoritative source for Result.Model (issue #975).
		Models *modelState `json:"models"`
		Meta   *modelMeta  `json:"_meta"`
	} `json:"result"`
	Error *struct {
		Message string `json:"message"`
		Data    *struct {
			ErrorKind string `json:"errorKind"`
		} `json:"data"`
	} `json:"error"`
	Meta *modelMeta `json:"_meta"`
}

// modelState mirrors the ACP SessionModelState object. Only the id of the
// currently bound model is needed here; the availableModels list is ignored.
type modelState struct {
	CurrentModelID string `json:"currentModelId"`
}

// modelMeta picks the effective model id out of a `_meta` envelope for adapters
// that surface it there instead of (or as well as) the SessionModelState — the
// claude-agent-acp adapter nests its extras under `_meta.claudeCode`, so both
// the top-level and the claudeCode-nested keys are probed. Empty when absent.
type modelMeta struct {
	Model      string `json:"model"`
	ModelID    string `json:"modelId"`
	ClaudeCode struct {
		Model   string `json:"model"`
		ModelID string `json:"modelId"`
	} `json:"claudeCode"`
	// Quota is gemini-cli's (`gemini --acp`) usage envelope. It carries the
	// token counts and the resolved model(s) under result._meta.quota — a
	// different place from Claude's result.usage and the session/new
	// model-state. Nil for every other adapter. Without reading it a gemini
	// run records 0 tokens and model "auto", so the per-issue cost cap never
	// triggers (issue #1384).
	Quota *geminiQuota `json:"quota"`
}

// model returns the first non-empty model id carried by the envelope, or "".
func (m *modelMeta) model() string {
	if m == nil {
		return ""
	}
	for _, v := range []string{m.Model, m.ModelID, m.ClaudeCode.Model, m.ClaudeCode.ModelID} {
		if v != "" {
			return v
		}
	}
	// gemini reports the model it resolved (e.g. "gemini-3.5-flash") under
	// _meta.quota.model_usage, never in the fields above — and its session/new
	// model-state is the generic "auto". Preferring this concrete id means the
	// terminal result's model overrides the earlier "auto" (messageModel takes
	// the last non-empty id seen).
	return m.Quota.model()
}

// geminiQuota mirrors result._meta.quota as gemini-cli reports it: the total
// token_count for the turn and a per-model model_usage[] breakdown. Claude does
// not emit this (its usage is result.usage); Claude's _meta.quota stays nil.
type geminiQuota struct {
	TokenCount struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"token_count"`
	ModelUsage []struct {
		Model      string `json:"model"`
		TokenCount struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"token_count"`
	} `json:"model_usage"`
}

// usage returns the quota's token totals as a usageBreakdown. token_count is
// gemini's own sum across model_usage[]; when it is absent but per-model counts
// are present they are summed as a fallback. The cache/total fields stay zero —
// gemini reports neither, and the cost cap prices off input/output only.
func (q *geminiQuota) usage() usageBreakdown {
	in, out := q.TokenCount.InputTokens, q.TokenCount.OutputTokens
	// Fall back per-field (not all-or-nothing) to the model_usage[] sum for any
	// top-level field that is absent (zero), so a payload reporting usage only
	// per-model still prices the run and one zero field can't suppress the
	// other. A non-zero top-level field is gemini's authoritative cross-model
	// sum and wins, so this never double-counts.
	if in == 0 || out == 0 {
		var si, so int
		for _, m := range q.ModelUsage {
			si += m.TokenCount.InputTokens
			so += m.TokenCount.OutputTokens
		}
		if in == 0 {
			in = si
		}
		if out == 0 {
			out = so
		}
	}
	return usageBreakdown{InputTokens: in, OutputTokens: out}
}

// model returns the first non-empty resolved model from model_usage[], or "".
// A run that spans models records the primary (first) one; the cost cap prices
// off tokens, so the model id is for observability.
func (q *geminiQuota) model() string {
	if q == nil {
		return ""
	}
	for _, m := range q.ModelUsage {
		if m.Model != "" {
			return m.Model
		}
	}
	return ""
}

// updateEnvelope is the params.update payload of a session/update. It carries
// the discriminator, the chunk content for message/thought updates and the
// running-notification fields for usage_update. The breakdown aliases at the
// top level are decoded through a *usageBreakdown so its custom UnmarshalJSON
// resolves the acpx alias set — it is only populated when the sender skipped
// the documented _meta.usage envelope.
type updateEnvelope struct {
	SessionUpdate string `json:"sessionUpdate"`
	Content       struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Used int             `json:"used"`
	Size int             `json:"size"`
	Cost *usageCostField `json:"cost"`
	Meta *struct {
		Usage      *usageBreakdown `json:"usage"`
		Model      string          `json:"model"`
		ModelID    string          `json:"modelId"`
		ClaudeCode struct {
			Model   string `json:"model"`
			ModelID string `json:"modelId"`
		} `json:"claudeCode"`
	} `json:"_meta"`
	// Top-level breakdown fields for adapters that skip the _meta envelope.
	// A pointer so an absent field decodes as nil and we can tell "no
	// breakdown at the top level" from "top-level breakdown of all zeros".
	Usage *usageBreakdown `json:"-"`
}

// UnmarshalJSON re-decodes an update payload with a second pass that reads
// the breakdown aliases at the top level. The default decoder cannot do this
// alongside the other named fields because usageBreakdown has its own
// UnmarshalJSON — embedding it would promote the method and shadow every
// other field on the envelope. A second pass keeps the aliases in one place.
func (u *updateEnvelope) UnmarshalJSON(data []byte) error {
	type raw updateEnvelope
	var r raw
	if err := json.Unmarshal(data, &r); err != nil {
		return err
	}
	*u = updateEnvelope(r)
	// Try the breakdown at the top level only when no _meta.usage envelope
	// was present. probeUsage picks out the aliases and returns nil when the
	// payload carries none of them.
	if u.Meta == nil || u.Meta.Usage == nil {
		if probe := probeUsage(data); probe != nil {
			u.Usage = probe
		}
	}
	return nil
}

// probeUsage looks for any of the acpx alias keys at the top level of an
// update payload and returns the decoded breakdown, or nil when none of them
// is present. It skips the object when neither cache nor total keys are
// present — the plain inputTokens/outputTokens on a claude-agent-acp update
// have never been observed, so decoding one would only produce a spurious
// zero-value breakdown that overwrote something else.
func probeUsage(data []byte) *usageBreakdown {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return nil
	}
	has := func(names ...string) bool {
		for _, n := range names {
			if _, ok := keys[n]; ok {
				return true
			}
		}
		return false
	}
	if !has(
		"cachedReadTokens", "cacheReadInputTokens", "cache_read_input_tokens",
		"cachedWriteTokens", "cacheCreationInputTokens", "cache_creation_input_tokens",
		"totalTokens", "total_tokens",
	) {
		return nil
	}
	var u usageBreakdown
	if err := json.Unmarshal(data, &u); err != nil {
		return nil
	}
	return &u
}

// usageBreakdown is the token-count payload acpx normalises out of either the
// terminal session/prompt result.usage or a usage_update notification's
// _meta.usage / top-level fields. The camelCase and snake_case aliases match
// the USAGE_BREAKDOWN_FIELDS list in acpx 0.12 dist/runtime.js — the adapter
// (not acpx) decides which one arrives, so both must decode into the same
// slot. UnmarshalJSON below preserves the highest-signal value across aliases
// so a partial payload does not overwrite a full one with a zero.
type usageBreakdown struct {
	InputTokens       int
	OutputTokens      int
	CachedReadTokens  int
	CachedWriteTokens int
	TotalTokens       int
}

// UnmarshalJSON accepts every alias acpx normalises. A field wins if it is
// non-zero — later aliases with a zero value do not clobber an earlier
// non-zero one, so the JSON object order does not affect the outcome.
func (u *usageBreakdown) UnmarshalJSON(data []byte) error {
	var raw struct {
		InputTokens             *int `json:"inputTokens"`
		InputTokensSnake        *int `json:"input_tokens"`
		OutputTokens            *int `json:"outputTokens"`
		OutputTokensSnake       *int `json:"output_tokens"`
		CachedReadTokens        *int `json:"cachedReadTokens"`
		CacheReadInputTokens    *int `json:"cacheReadInputTokens"`
		CacheReadInputSnake     *int `json:"cache_read_input_tokens"`
		CachedWriteTokens       *int `json:"cachedWriteTokens"`
		CacheCreationInputCamel *int `json:"cacheCreationInputTokens"`
		CacheCreationInputSnake *int `json:"cache_creation_input_tokens"`
		TotalTokens             *int `json:"totalTokens"`
		TotalTokensSnake        *int `json:"total_tokens"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	pick := func(dst *int, srcs ...*int) {
		for _, s := range srcs {
			if s != nil && *s != 0 {
				*dst = *s
				return
			}
		}
		for _, s := range srcs {
			if s != nil {
				*dst = *s
				return
			}
		}
	}
	pick(&u.InputTokens, raw.InputTokens, raw.InputTokensSnake)
	pick(&u.OutputTokens, raw.OutputTokens, raw.OutputTokensSnake)
	pick(&u.CachedReadTokens, raw.CachedReadTokens, raw.CacheReadInputTokens, raw.CacheReadInputSnake)
	pick(&u.CachedWriteTokens, raw.CachedWriteTokens, raw.CacheCreationInputCamel, raw.CacheCreationInputSnake)
	pick(&u.TotalTokens, raw.TotalTokens, raw.TotalTokensSnake)
	return nil
}

// usageCostField is the {amount, currency} object acpx emits on the final
// usage_update of some runs. Non-USD currencies are dropped rather than
// silently converted — a future currency would need explicit handling.
type usageCostField struct {
	Amount   float64 `json:"amount"`
	Currency string  `json:"currency"`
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
		// The effective model is reported on the session/new response's
		// model-state and, for some adapters, echoed in a `_meta` hint. Take
		// the last non-empty id seen so a mid-run model change (a resumed
		// session rebinding) is reflected; never clear a known id with "".
		if id := messageModel(m); id != "" {
			res.Model = id
		}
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
			case "usage_update":
				// acpx 0.12 introduced a running usage_update notification
				// carrying the session's context-window position (used/size)
				// and, on some final ticks, a {cost:{amount,currency}}
				// object. The token breakdown (cache-read / cache-write /
				// total) is accepted from _meta.usage or the top-level
				// aliases too so a future adapter that reports it under the
				// running notification lights up without a code change. The
				// terminal prompt result stays authoritative for the
				// breakdown when it is present (see below); usage_update
				// only fills in fields the terminal result never carried,
				// so a stream with both agrees with acpx's own runtime.
				// Reasoning: acpx renders the last usage_update as the
				// live counter; taking the last one here matches the UI.
				u := m.Params.Update
				if u.Used != 0 {
					res.ContextUsed = u.Used
				}
				if u.Size != 0 {
					res.ContextSize = u.Size
				}
				if u.Cost != nil && strings.EqualFold(u.Cost.Currency, "USD") && u.Cost.Amount > 0 {
					res.CostUSD = u.Cost.Amount
				}
				// Prefer the documented _meta.usage envelope; fall back to
				// the top-level breakdown adapters that skip the envelope
				// still emit. The terminal result's breakdown wins later,
				// so this only matters for a usage_update-only stream.
				switch {
				case u.Meta != nil && u.Meta.Usage != nil:
					mergeUsageBreakdown(&res, *u.Meta.Usage)
				case u.Usage != nil:
					mergeUsageBreakdown(&res, *u.Usage)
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
			switch {
			case m.Result.Usage != nil:
				// Terminal usage is authoritative — a running usage_update
				// may have reported a partial breakdown earlier in the same
				// stream, but the prompt result is the one acpx bills against.
				overwriteUsageBreakdown(&res, *m.Result.Usage)
			case m.Result.Meta != nil && m.Result.Meta.Quota != nil:
				// gemini reports its usage under result._meta.quota, not
				// result.usage, so without this branch a gemini run records 0
				// tokens and the per-issue cost cap never triggers (#1384).
				// Terminal and authoritative, same as the result.usage path.
				overwriteUsageBreakdown(&res, m.Result.Meta.Quota.usage())
			}
		}
		if m.Error != nil {
			res.ErrorMessage = m.Error.Message
			if m.Error.Data != nil {
				res.ErrorKind = m.Error.Data.ErrorKind
			}
			if res.ErrorKind == "" && insufficientCreditsRE.MatchString(res.ErrorMessage) {
				res.ErrorKind = "insufficient_credits"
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

// messageModel returns the effective model id an ACP message carries, or "".
// The authoritative source is the session/new response's SessionModelState
// (result.models.currentModelId); a `_meta` model hint on the result, the
// top-level message or a session/update notification is accepted as a fallback
// for adapters that report the model there instead (issue #975).
func messageModel(m rpcMsg) string {
	if m.Result != nil {
		if m.Result.Models != nil && m.Result.Models.CurrentModelID != "" {
			return m.Result.Models.CurrentModelID
		}
		if id := m.Result.Meta.model(); id != "" {
			return id
		}
	}
	if id := m.Meta.model(); id != "" {
		return id
	}
	if meta := m.Params.Update.Meta; meta != nil {
		for _, v := range []string{meta.Model, meta.ModelID, meta.ClaudeCode.Model, meta.ClaudeCode.ModelID} {
			if v != "" {
				return v
			}
		}
	}
	return ""
}

// mergeUsageBreakdown copies each non-zero field from a running usage_update
// into the result. Zero-valued fields never overwrite an earlier non-zero
// one, so a partial usage_update tick (e.g. one carrying only inputTokens)
// does not clobber the breakdown collected from a fuller tick before it.
func mergeUsageBreakdown(res *Result, u usageBreakdown) {
	if u.InputTokens != 0 {
		res.InputTokens = u.InputTokens
	}
	if u.OutputTokens != 0 {
		res.OutputTokens = u.OutputTokens
	}
	if u.CachedReadTokens != 0 {
		res.CachedReadTokens = u.CachedReadTokens
	}
	if u.CachedWriteTokens != 0 {
		res.CachedWriteTokens = u.CachedWriteTokens
	}
	if u.TotalTokens != 0 {
		res.TotalTokens = u.TotalTokens
	}
}

// overwriteUsageBreakdown copies every field from the terminal session/prompt
// result.usage into res, including zero values. The terminal usage is
// authoritative: a genuine end_turn that consumed zero output tokens (the
// hollow-run signature) must not inherit a leftover non-zero count from an
// earlier usage_update tick, or issue #590's guard misfires.
func overwriteUsageBreakdown(res *Result, u usageBreakdown) {
	res.InputTokens = u.InputTokens
	res.OutputTokens = u.OutputTokens
	res.CachedReadTokens = u.CachedReadTokens
	res.CachedWriteTokens = u.CachedWriteTokens
	res.TotalTokens = u.TotalTokens
}

// rateLimitResetRE matches the "resets [<Mon> <D>, ] <H>(:MM)? (am|pm) (<zone>)"
// tail of an Anthropic quota error. It covers both shapes Claude emits:
//   - the hourly / extra-usage limit: "You've hit your limit · resets 9am (UTC)"
//     / "resets 10:30pm (UTC)" — a bare clock time.
//   - the weekly limit: "You've hit your weekly limit · resets Aug 24, 3pm
//     (Europe/Berlin)" — a full calendar date that can be days out (issue #1145).
//
// The parenthesised zone is required and must resolve (UTC, or an IANA name
// like Europe/Berlin): Claude renders the reset time in the caller's local zone
// and only names the zone we can trust it against when acpx asks for it, so
// without a loadable zone we cannot anchor the clock time to a real instant.
// Groups: 1=month (opt), 2=day (opt), 3=hour, 4=minute (opt), 5=am/pm, 6=zone.
var rateLimitResetRE = regexp.MustCompile(`(?i)resets\s+(?:([a-z]{3,9})\.?\s+(\d{1,2}),?\s+)?(\d{1,2})(?::(\d{2}))?\s*(am|pm)\s*\(([^)]+)\)`)

// weeklyLimitRE matches the "weekly limit" phrasing Anthropic uses for the
// multi-day quota, distinct from the hourly / extra-usage limit. The Web UI
// keys the banner heading off this so an operator can tell a short hourly
// cooldown apart from a week-long park (issue #1145).
var weeklyLimitRE = regexp.MustCompile(`(?i)weekly limit`)

// RateLimitScope classifies which Anthropic quota an error message reports.
// RateLimitScopeWeekly is the multi-day weekly cap; the empty string is the
// default (hourly / extra-usage) limit. The value is persisted in cooldown.json
// and surfaced through the agent-quota API so the banner can render a distinct
// heading (issue #1145).
const (
	RateLimitScopeWeekly  = "weekly"
	RateLimitScopeDefault = ""
)

// RateLimitScope reports the quota scope named by an Anthropic error message:
// RateLimitScopeWeekly when it is a weekly-limit hit, RateLimitScopeDefault
// otherwise (including non-quota messages — callers gate on RateLimitReset /
// ErrorKind for whether it is a quota error at all).
func RateLimitScope(msg string) string {
	if weeklyLimitRE.MatchString(msg) {
		return RateLimitScopeWeekly
	}
	return RateLimitScopeDefault
}

// monthByName maps the abbreviated and full English month names Claude uses in
// a weekly-limit reset date ("Aug 24" / "August 24") to a time.Month. Lookup is
// lower-cased and trailing-dot-stripped by parseResetMonth.
var monthByName = map[string]time.Month{
	"jan": time.January, "january": time.January,
	"feb": time.February, "february": time.February,
	"mar": time.March, "march": time.March,
	"apr": time.April, "april": time.April,
	"may": time.May,
	"jun": time.June, "june": time.June,
	"jul": time.July, "july": time.July,
	"aug": time.August, "august": time.August,
	"sep": time.September, "sept": time.September, "september": time.September,
	"oct": time.October, "october": time.October,
	"nov": time.November, "november": time.November,
	"dec": time.December, "december": time.December,
}

func parseResetMonth(s string) (time.Month, bool) {
	m, ok := monthByName[strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), ".")]
	return m, ok
}

// loadResetZone resolves the parenthesised zone in a reset message to a
// *time.Location. "UTC" is honoured directly; any other value must be a
// loadable IANA name (e.g. Europe/Berlin). A bare abbreviation like "PST" that
// LoadLocation cannot resolve returns ok=false, so the caller refuses to guess
// at an instant it cannot anchor.
func loadResetZone(tz string) (*time.Location, bool) {
	tz = strings.TrimSpace(tz)
	if strings.EqualFold(tz, "UTC") {
		return time.UTC, true
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, false
	}
	return loc, true
}

// RateLimitReset returns the next UTC time named by an Anthropic quota error.
// It handles both the bare-clock hourly limit ("resets 9am (UTC)") and the
// dated weekly limit ("resets Aug 24, 3pm (Europe/Berlin)", issue #1145).
// ok=false when msg does not match or its zone cannot be resolved.
//
// A bare clock time with no date is anchored to today in the named zone and
// rolled forward 24h when already at or past now — the hourly limit always
// resets within the day. A dated reset is scheduled on the exact calendar day
// named (weekly resets are genuinely days out) and only rolls forward a year
// when the named date has already passed, guarding the Dec→Jan boundary.
func RateLimitReset(msg string, now time.Time) (time.Time, bool) {
	m := rateLimitResetRE.FindStringSubmatch(msg)
	if m == nil {
		return time.Time{}, false
	}
	hour, err := strconv.Atoi(m[3])
	if err != nil || hour < 1 || hour > 12 {
		return time.Time{}, false
	}
	minute := 0
	if m[4] != "" {
		minute, err = strconv.Atoi(m[4])
		if err != nil || minute < 0 || minute > 59 {
			return time.Time{}, false
		}
	}
	switch strings.ToLower(m[5]) {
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
	loc, ok := loadResetZone(m[6])
	if !ok {
		return time.Time{}, false
	}
	nowLoc := now.In(loc)
	if m[1] != "" && m[2] != "" {
		month, ok := parseResetMonth(m[1])
		if !ok {
			return time.Time{}, false
		}
		day, err := strconv.Atoi(m[2])
		if err != nil || day < 1 || day > 31 {
			return time.Time{}, false
		}
		reset := time.Date(nowLoc.Year(), month, day, hour, minute, 0, 0, loc)
		if reset.Before(nowLoc) {
			reset = time.Date(nowLoc.Year()+1, month, day, hour, minute, 0, 0, loc)
		}
		return reset.UTC(), true
	}
	reset := time.Date(nowLoc.Year(), nowLoc.Month(), nowLoc.Day(), hour, minute, 0, 0, loc)
	if !reset.After(nowLoc) {
		reset = reset.Add(24 * time.Hour)
	}
	return reset.UTC(), true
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
// That class is caught at the worker preflight (issue #816) with a message
// that names the cause outright, before acpx is even invoked. (The former
// per-Pod .acpx mount isolation was removed once PV-free workers became the
// only mode — a per-Pod emptyDir $HOME needs no isolation, and its root-owned
// mount points broke acpx's own chmod; see the acpx-sessions fix.)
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
// Upstream fix (shipped in acpx v0.13.0): https://github.com/openclaw/acpx/pull/444
// renamed the status to "agent starting".
//
// That PR does NOT make this exclusion removable, and it never will. Two
// reasons: older acpx builds still print the old wording, and matching it was
// wrong on its own terms — a session-connection status is not an auth signal,
// whatever it is called. Keep the negative match here permanently; the upstream
// rename only stops the string being alarming in logs.
// "failed to refresh oauth token" and "oauth session expired" are the SAME
// condition as "failed to authenticate", reported with different wording.
// Claude Code emits whichever fits the sub-case; the outcome is identical — the
// fleet credential could not be renewed and no run can authenticate until an
// operator reconnects.
//
// Missing them was expensive (issue #1435). A run failing with
//
//	Internal error: Failed to refresh OAuth token: another Claude Code process
//	is refreshing it or exited mid-refresh. This is usually transient; retry in
//	a minute, and if it persists close other Claude Code processes or sign in again
//
// did not match, so instead of arming the fleet auth hold it took the generic
// failure path: that text was posted verbatim to the issue, the infra retry
// budget was burned on runs that could never succeed, and the issue escalated
// to NeedSupervisor. The message actively misleads — it says "transient",
// "retry", and "close other Claude Code processes", none of which apply to an
// expired fleet credential. A reader who follows it looks for a phantom
// concurrent process instead of reconnecting.
//
// Arming the hold on these is safe even if a refresh ever does fail for a
// genuinely transient reason: the hold carries a backstop expiry, and a
// credential that becomes valid again releases it (the
// credentials-modified-after-start check, issue #1162).
var authErrorRE = regexp.MustCompile(`(?i)failed to authenticate|failed to refresh oauth token|oauth session expired|\b401\b[^\n]*(invalid|unauthorized|authentication|credentials|token|api key)|invalid[^\n]*(api key|token|authentication credentials|oauth)|authentication_failed`)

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

// RateLimitLine returns the first line of s that names an Anthropic quota
// reset, or "" when none does. It is the rate-limit sibling of AuthErrorLine:
// when acpx fails while *starting* a session it reports only the generic
// "Session queue owner failed to start" wrapper and the real quota error
// reaches the agent's stderr and nowhere else, so a classifier that reads
// Result.ErrorMessage alone is blind to it (issue #792).
//
// Only a line carrying a reset that RateLimitReset can actually parse ("resets 9am
// (UTC)", "resets Aug 24, 3pm (Europe/Berlin)") matches. A bare "rate limit"
// mention is deliberately not enough: acpx and the agent CLIs print quota
// wording on stderr in contexts that are not a quota failure, and parking the
// whole fleet on stderr chatter is the expensive mistake here (issue #801) —
// the same lesson AuthErrorLine had to learn. Every real Anthropic quota error
// carries the reset tail, so requiring it costs no coverage.
func RateLimitLine(s string, now time.Time) string {
	if s == "" {
		return ""
	}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if _, ok := RateLimitReset(line, now); ok {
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

// ReadResult reads and parses runDir/OutputFile. The read goes through the
// RunStore seam (issue #1089); the fs backend reads the file as before.
func ReadResult(runDir string) (Result, error) {
	data, err := fsStore.GetOutput(runDir)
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

// insufficientCreditsRE matches OpenRouter 402 / credit exhaustion messages.
var insufficientCreditsRE = regexp.MustCompile(`(?i)(?:\b402\b|payment required|insufficient credits|out of credits|insufficient balance)`)

// IsInsufficientCredits reports whether the result represents an OpenRouter credit exhaustion error.
func IsInsufficientCredits(res Result) bool {
	if strings.EqualFold(res.ErrorKind, "insufficient_credits") {
		return true
	}
	return insufficientCreditsRE.MatchString(res.ErrorMessage)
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
// In setup-token mode (an agentloop-managed long-lived token is on disk,
// issue #1352) the credential this describes is the token, not the session
// file: valid means "present and not past its expiry".
func AuthCredentialsValid(home string, now time.Time) bool {
	if claudeSetupTokenMode(home) {
		return claudeSetupTokenValid(home, now)
	}
	return readCredentials(home).valid(now)
}

// claudeSetupTokenMode reports whether an agentloop-managed setup-token is the
// credential the predicates in this file describe.
//
// It keys on the FILE, not on claudeCredentialMode's environment check, for two
// reasons. These predicates answer "what is the state of the credential
// agentloop manages", and an operator-supplied environment credential is not
// one — agentloop knows neither its expiry nor its fingerprint, which is
// exactly why claudeUsesSubscriptionOAuth skips the preflight for it. And a
// file-only rule keeps them deterministic: an ANTHROPIC_* variable that happens
// to be set in a developer's or CI's shell cannot change what they report.
// ClaudeCredentialState.Mode carries the three-way distinction instead.
func claudeSetupTokenMode(home string) bool {
	_, ok := ReadClaudeSetupToken(home)
	return ok
}

// AuthCredentialsRefreshable reports whether Claude Code can still renew the
// credential on disk by itself, i.e. a refreshToken is present and its own
// expiry (refreshTokenExpiresAt) is strictly in the future.
//
// This is the "the accessToken lapsed but nobody needs to log in" state. The
// accessToken lives ~8h while the refreshToken lives ~24d, and Claude Code
// refreshes the former from the latter *precisely when it has expired*: its
// OAuth provider returns the cached token only while it is still fresh and
// otherwise POSTs grant_type=refresh_token, failing only when no refreshToken
// is available. Treating an expired accessToken as "signed out" therefore threw
// away weeks of usable session and forced an interactive reconnect every ~8h
// (issue #1415).
//
// A credential with no refreshToken at all, or whose refreshTokenExpiresAt is
// in the past, is NOT refreshable: those are the genuine "an operator must
// reconnect" states.
//
// An ABSENT refreshTokenExpiresAt (<=0) alongside a present refreshToken IS
// treated as refreshable. This reverses the original reading of that case, for
// a measured reason: the credential the Reconnect-Claude flow actually writes
// does not contain the field at all, so treating absent as "not refreshable"
// made #1415's fix inert and left the ~8h accessToken expiry setting the
// re-authentication cadence anyway — the fleet parked roughly every 8 hours and
// needed a human each time (issue #1427).
//
// Attempting the refresh is not "silently handing a dead token to a run": the
// CLI POSTs grant_type=refresh_token and gets an immediate success or a concrete
// OAuth error, and a failure surfaces the normal way as acpx's
// authentication_failed. That is the same risk profile claudeAuthPreflight
// already accepts for a token that is unexpired on disk but revoked
// server-side. The preflight exists to catch the state that HANGS (issue #746),
// and a refresh attempt fails fast rather than hanging, so absent metadata does
// not belong in it.
// In setup-token mode this is always false, and that is not a degradation:
// a setup-token carries no refreshToken and nothing renews it. Rotation is a
// deliberate human act (mint a new one, paste it in), so there is never a
// "the CLI can heal this itself" state to let through.
func AuthCredentialsRefreshable(home string, now time.Time) bool {
	if claudeSetupTokenMode(home) {
		return false
	}
	return readCredentials(home).refreshable(now)
}

// valid reports whether the accessToken itself is still usable. A nil receiver
// (no readable credential) is never valid.
func (c *credentials) valid(now time.Time) bool {
	if c == nil || c.ExpiresAt <= 0 {
		return false
	}
	return time.UnixMilli(c.ExpiresAt).After(now)
}

// refreshable reports whether Claude Code can still renew this credential by
// itself. A nil receiver is never refreshable. It deliberately ignores
// ExpiresAt: the CLI takes its refresh path for any non-fresh accessToken,
// including the expiresAt<=0 state, so what matters here is only whether a live
// refreshToken remains to renew from.
func (c *credentials) refreshable(now time.Time) bool {
	if c == nil || c.RefreshToken == "" {
		return false
	}
	if c.RefreshTokenExpiresAt > 0 {
		return time.UnixMilli(c.RefreshTokenExpiresAt).After(now)
	}
	// Expiry metadata absent. The credential the reconnect flow writes never
	// carries this field, so absent is the NORMAL shape, not a red flag —
	// reading it as "not refreshable" is what parked the fleet every ~8h
	// (#1427). Trust the refreshToken, but only when the accessToken shows a
	// real (if lapsed) expiry.
	//
	// expiresAt<=0 stays NOT refreshable on purpose: that is the distinct
	// pathological state a failed silent refresh leaves behind, observed dead on
	// 2026-08-25 ("OAuth session expired and could not be refreshed"). Keeping
	// it unrefreshable preserves the reconnect banner for the genuinely broken
	// credential while removing the 8-hourly false alarm for the healthy one.
	return c.ExpiresAt > 0
}

// ClaudeCredentialState is the telemetry view of the Claude subscription
// credential — everything an operator needs to tell a recoverable lapse from one
// that needs a human, without exec-ing into the daemon.
//
// The refresh fields exist because the accessToken half alone cannot answer the
// question that matters. An expiresAt<=0 hold and an ordinary 8h lapse look
// identical in Connected/Expired, yet the first needs a reconnect only when the
// refreshToken died with it — and nothing we logged recorded that, so the
// 2026-09-28 fleet hold could not be classified after the fact (issue #1423).
type ClaudeCredentialState struct {
	// Connected is true when a claudeAiOauth block is present on disk.
	Connected bool
	// Expired follows the same rule as the Web UI reconnect banner: an expiry at
	// or before now, OR a non-positive expiresAt — the unusable "expiresAt:0"
	// state the 2026-08-25 incident hid (see claudeAuth.Status and #1178).
	Expired bool
	// ExpiresAtRaw is the raw accessToken expiresAt as stored, so a trace shows
	// the exact value.
	ExpiresAtRaw int64
	// RefreshTokenPresent is true when a non-empty refreshToken is on disk.
	RefreshTokenPresent bool
	// RefreshTokenExpiresAtRaw is the raw refreshTokenExpiresAt as stored — the
	// session's real lifetime (~24d), as opposed to the ~8h accessToken.
	RefreshTokenExpiresAtRaw int64
	// Refreshable is the decision the worker preflight actually makes: Claude
	// Code can still renew this credential itself, so an expired accessToken is
	// not an outage. It is exactly AuthCredentialsRefreshable's rule.
	Refreshable bool
	// Mode names which credential a run in this process environment actually
	// authenticates with: ClaudeCredentialModeOAuth, …SetupToken or
	// …OperatorEnv. It is the single place every consumer — the run-outcome
	// log, the auth-hold remediation copy, the Web UI status — reads the mode
	// from, so none of them has to re-derive it and arrive at a different
	// answer (issue #1352).
	//
	// The remaining fields describe the credential agentloop MANAGES, which in
	// operator-env mode is not the one in use: agentloop knows neither that
	// credential's expiry nor its fingerprint. Mode is what makes that
	// readable rather than misleading.
	Mode string
	// SetupTokenExpiresAtSource is ClaudeSetupToken.ExpiresAtSource in
	// setup-token mode, and empty otherwise. "estimated" means nobody
	// confirmed the date — the one state in which a dead fleet gets no
	// advance warning at all, so it has to be visible in telemetry too.
	SetupTokenExpiresAtSource string
}

// ClaudeCredentialHealth reports the Claude subscription OAuth token's state at
// $HOME/.claude/.credentials.json for telemetry at the run's decision points
// (issue #1179). It never fails: a missing / unreadable / malformed file is
// reported as Connected=false, Expired=true and everything else zero.
//
// One read feeds every field, so the accessToken and refreshToken halves can
// never describe different versions of a file that concurrent runs rewrite.
func ClaudeCredentialHealth(home string, now time.Time) ClaudeCredentialState {
	mode := claudeCredentialMode(home)
	if tok, ok := ReadClaudeSetupToken(home); ok {
		// A setup-token has no refreshToken half to report: nothing renews it,
		// so RefreshTokenPresent / Refreshable are honestly false and the
		// operator's only remedy is a rotation. ExpiresAtRaw carries the
		// token's expiry in the same ms-epoch unit as the OAuth session's, so a
		// single trace query reads both modes.
		return ClaudeCredentialState{
			Connected:                 true,
			Expired:                   !tok.ExpiresAt.After(now),
			ExpiresAtRaw:              tok.ExpiresAt.UnixMilli(),
			Mode:                      mode,
			SetupTokenExpiresAtSource: tok.ExpiresAtSource,
		}
	}
	creds := readCredentials(home)
	if creds == nil {
		return ClaudeCredentialState{Expired: true, Mode: mode}
	}
	return ClaudeCredentialState{
		Connected:                true,
		Expired:                  !creds.valid(now),
		ExpiresAtRaw:             creds.ExpiresAt,
		RefreshTokenPresent:      creds.RefreshToken != "",
		RefreshTokenExpiresAtRaw: creds.RefreshTokenExpiresAt,
		Refreshable:              creds.refreshable(now),
		Mode:                     mode,
	}
}

// CredentialsFingerprint returns a short, stable digest of the Claude OAuth
// token currently on disk, or "" when there is none.
//
// It is the loop's answer to "have the credentials actually changed?", which
// is the only trustworthy signal that an operator re-authenticated. The token
// text itself is never stored — only this digest — so an auth hold recorded
// against a bad token can be compared with what is on disk later without
// keeping a secret in the state file.
// In setup-token mode it digests the setup-token instead, so a RE-MINTED token
// releases an auth hold on the next tick rather than making the fleet wait out
// the 30-minute authHoldBackstop (issue #1352).
func CredentialsFingerprint(home string) string {
	if claudeSetupTokenMode(home) {
		return claudeSetupTokenFingerprint(home)
	}
	creds := readCredentials(home)
	if creds == nil || creds.AccessToken == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(creds.AccessToken))
	return hex.EncodeToString(sum[:8])
}

// CredentialsModTime returns the modification time of $HOME/.claude/.credentials.json
// and true if the file exists and can be stat'd, or zero time and false otherwise.
//
// In setup-token mode it reports the token file's mtime, so the loop's
// "credentials replaced mid-flight" skip (internal/loop) recognises a rotation
// that happened after a run was dispatched.
func CredentialsModTime(home string) (time.Time, bool) {
	if claudeSetupTokenMode(home) {
		return claudeSetupTokenModTime(home)
	}
	if home == "" {
		return time.Time{}, false
	}
	info, err := os.Stat(filepath.Join(home, ".claude", ".credentials.json"))
	if err != nil {
		return time.Time{}, false
	}
	return info.ModTime(), true
}

// AuthHoldReleased reports whether an auth hold recorded against the token
// fingerprint recordedCreds has been resolved by an operator reconnect. It is
// the single predicate behind both readers of an auth-reason cooldown — the
// loop runner (getCooldown / effectiveCooldown, internal/loop) and the Web UI
// reconnect banner (Data.AuthHeldLoops, internal/webui) — so the two can no
// longer diverge on when a hold is over (issue #1163).
//
// The hold releases only when the credentials on disk are unexpired AND their
// fingerprint differs from the ones that failed: a reconnect writes a new
// token, which is exactly the operator action we want to resume on. An empty
// recordedCreds is a legacy hold (pre-#794) with no fingerprint to compare, so
// it falls back to the expiry-only rule rather than pinning until the backstop.
//
// "Unexpired" alone is not enough — see CredentialsFingerprint: a token revoked
// server-side keeps its future expiry on disk, so only a changed fingerprint
// proves someone re-authenticated.
func AuthHoldReleased(home string, now time.Time, recordedCreds string) bool {
	if !AuthCredentialsValid(home, now) {
		return false
	}
	if recordedCreds == "" {
		return true
	}
	return CredentialsFingerprint(home) != recordedCreds
}

// credentials is the subset of .credentials.json the loop reads.
//
// ExpiresAt is the short-lived accessToken expiry (~8h). RefreshToken and
// RefreshTokenExpiresAt describe the far longer session (~24d) Claude Code
// renews that accessToken from, and are what distinguish "needs a refresh the
// CLI can do itself" from "needs a human" — see AuthCredentialsRefreshable.
type credentials struct {
	AccessToken           string `json:"accessToken"`
	ExpiresAt             int64  `json:"expiresAt"`
	RefreshToken          string `json:"refreshToken"`
	RefreshTokenExpiresAt int64  `json:"refreshTokenExpiresAt"`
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

// CauseOnlyOnStderr reports whether a failed result carries no cause of its
// own, so the real one can only be on the agent's stderr: either acpx's opaque
// queue-owner startup wrapper, or no error message at all (a stream that died
// before writing a terminal record).
//
// It is the gate every stderr-consulting classifier must pass first. Scanning
// stderr unconditionally is not safe: an agent that hit a per-request 429,
// printed the quota line, retried past it and failed twenty minutes later on a
// genuine tool error would have that stale line still sitting in the 16 KiB
// tail — and a classifier reading it would park the whole loop for hours on a
// failure that must escalate. A false park is the expensive mistake here
// (issues #801, #815); restricting the fallback to results that admit they know
// nothing keeps it to the blind spot it exists for (issue #792).
func CauseOnlyOnStderr(res Result) bool {
	if res.ErrorMessage == "" {
		return true
	}
	return strings.Contains(res.ErrorMessage, queueOwnerStartupSignature)
}

// rateLimited reports whether a failed run hit an Anthropic quota limit,
// testing the parsed result first and — only for a result whose cause can
// only be on stderr — the agent's stderr tail second.
//
// It is the agent-package sibling of loop.rateLimitFailure. Both exist because
// IsRateLimit reads Result.ErrorMessage / Result.ErrorKind alone, and acpx
// reports a session that failed to *start* as the generic "Session queue owner
// failed to start" wrapper — the quota error itself only ever reaches stderr
// (issue #792).
func rateLimited(res Result, stderr string, now time.Time) bool {
	if IsRateLimit(res) || IsInsufficientCredits(res) {
		return true
	}
	if !CauseOnlyOnStderr(res) {
		return false
	}
	return RateLimitLine(stderr, now) != ""
}

// stderrTailCap bounds the in-memory copy of an agent's stderr kept for
// failure classification. Only the trailing error lines matter, and the buffer
// must not grow with a chatty agent's output.
const stderrTailCap = 16 * 1024

// tailBuffer keeps the trailing stderrTailCap bytes written through it.
//
// Writes come from the os/exec copier goroutine, which cmd.Wait joins before
// Run returns, so reads after the run are already sequenced; the mutex keeps
// that true if a second writer is ever teed in.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > stderrTailCap {
		t.buf = t.buf[len(t.buf)-stderrTailCap:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}
