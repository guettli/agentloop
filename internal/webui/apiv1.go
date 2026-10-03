package webui

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/loop"
	"github.com/guettli/agentloop/internal/metrics"
	"github.com/guettli/agentloop/internal/webui/apiv1"
	"github.com/guettli/agentloop/internal/webui/store"
)

// apiHandler implements apiv1.ServerInterface against the data + store layer.
// It only translates between the on-disk types (webui.IssueView,
// webui.RunDetail, store.User, …) and the spec-conformant apiv1.* shapes —
// the read logic itself lives in *Data and *store.Store.
type apiHandler struct{ s *Server }

// mountAPIv1 wires the generated /api/v1/* routes onto the server mux. Each
// operation is guarded by apiAuth (cookie or Bearer token), and param-parsing
// errors are surfaced as structured JSON instead of the default plain text.
func (s *Server) mountAPIv1() {
	h := &apiHandler{s: s}
	apiv1.HandlerWithOptions(h, apiv1.StdHTTPServerOptions{
		BaseRouter:  s.mux,
		Middlewares: []apiv1.MiddlewareFunc{s.apiAuth},
		ErrorHandlerFunc: func(w http.ResponseWriter, _ *http.Request, err error) {
			writeJSONError(w, http.StatusBadRequest, err.Error())
		},
	})
}

// apiAuth gates each /api/v1 operation behind a valid principal — either an
// agentloop_session cookie or an `Authorization: Bearer <token>` issued via
// `POST /api/v1/tokens`. Unauthenticated requests get a JSON 401 instead of
// HTML so the SPA / CLI can branch on the response shape. Bearer tokens are
// additionally scope-checked: an endpoint that declares `bearerAuth: [act]`
// rejects a read-only token with 403.
func (s *Server) apiAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := s.authenticatedPrincipal(r)
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if !p.viaCookie {
			required, _ := r.Context().Value(apiv1.BearerAuthScopes).([]string)
			for _, scope := range required {
				if !p.hasScope(scope) {
					writeJSONError(w, http.StatusForbidden,
						fmt.Sprintf("token is missing required scope %q", scope))
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// principal is one authenticated caller — either a browser session (cookie)
// or an API token (bearer). Cookie sessions carry no scope restriction; token
// sessions carry the persisted Token.Scopes set.
type principal struct {
	username  string
	viaCookie bool
	scopes    []string
}

// hasScope reports whether the principal satisfies the named scope, honouring
// the one implication in the scope model: `act` satisfies `config`, because
// `config` is a strict subset of it (store.TokenScopeConfig). The reverse does
// not hold — a config token must not reach an act endpoint.
//
// This has to live here rather than in the spec: oapi-codegen emits a single
// BearerAuthScopes context value per operation and apiAuth requires all of it,
// so declaring two alternative bearerAuth requirements would silently collapse
// to whichever came last. Do not "simplify" this to a plain equality check —
// that would 403 every pre-existing `act` token on the config endpoints.
func (p *principal) hasScope(scope string) bool {
	for _, s := range p.scopes {
		if s == scope {
			return true
		}
		if scope == store.TokenScopeConfig && s == store.TokenScopeAct {
			return true
		}
	}
	return false
}

// authenticatedPrincipal resolves the request to a principal, preferring the
// cookie when both are present. Cookie sessions always satisfy any scope; only
// bearer tokens are scope-checked.
func (s *Server) authenticatedPrincipal(r *http.Request) (*principal, bool) {
	if c, err := r.Cookie(SessionCookie); err == nil {
		if sess, ok, err := s.cfg.Store.GetSession(c.Value, s.now()); err == nil && ok {
			return &principal{username: sess.Username, viaCookie: true}, true
		}
	}
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		raw := strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
		if tok, ok, err := s.cfg.Store.LookupToken(raw, s.now()); err == nil && ok {
			return &principal{username: tok.Username, scopes: tok.Scopes}, true
		}
	}
	return nil, false
}

// authenticatedUser is the legacy username-only shim — used by handlers that
// only need the caller's name. New code should prefer authenticatedPrincipal
// so scope information stays on the call path.
func (s *Server) authenticatedUser(r *http.Request) (string, bool) {
	p, ok := s.authenticatedPrincipal(r)
	if !ok {
		return "", false
	}
	return p.username, true
}

// writeJSON serialises body as JSON with the given status code. Encoding
// errors are logged via the default handler — the response has already been
// committed by the time they surface, so there is no useful fallback.
func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// writeJSONError emits one of the spec's Error responses — a JSON object with
// a single "error" key. Used for every non-success status on /api/v1.
func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, apiv1.Error{Error: msg})
}

// writeJSONErrorCode is writeJSONError with a machine-readable code so a client
// can branch without parsing the human message (e.g. "forge-not-connected").
func writeJSONErrorCode(w http.ResponseWriter, status int, msg, code string) {
	c := code
	writeJSON(w, status, apiv1.Error{Error: msg, Code: &c})
}

// GetLoopTokenStats returns the per-loop "Token Spent" overview: top issues
// by total tokens plus a zero-filled per-UTC-day timeline (issue #525).
func (h *apiHandler) GetLoopTokenStats(w http.ResponseWriter, _ *http.Request, loop apiv1.LoopName, params apiv1.GetLoopTokenStatsParams) {
	days := 0
	if params.Days != nil {
		days = int(*params.Days)
	}
	stats, err := h.s.cfg.Data.TokenStats(loop, days, h.s.now())
	if errors.Is(err, fs.ErrNotExist) {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("loop %q not found", loop))
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, toAPITokenStatsView(stats))
}

// GetRunCostStats returns the cross-loop per-run cost / token / duration
// dashboard (issue #633): a leaderboard of the most expensive runs, group
// totals by loop and by phase, and a per-UTC-day timeline.
func (h *apiHandler) GetRunCostStats(w http.ResponseWriter, _ *http.Request, params apiv1.GetRunCostStatsParams) {
	days := 0
	if params.Days != nil {
		days = int(*params.Days)
	}
	stats, err := h.s.cfg.Data.RunCostStats(days, h.s.now())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, toAPIRunCostStatsView(stats))
}

// GetDashboard returns the summary strip data (per-loop + aggregated) plus
// the cross-loop "last issues" strip (issue #755). The recent-issues field is
// bundled into the dashboard payload rather than served from a dedicated
// endpoint so the existing `dashboard` SSE event refreshes it for free.
//
// First paint is served from the Poller's cached snapshot when one is
// available so the request cost drops to a byte copy — the snapshot is at
// most one poll interval stale, which is the same freshness the SSE stream
// already delivers (issue #908). Cache-miss (server just started, no tick
// yet) falls through to a live compute so a freshly started server still
// responds correctly.
func (h *apiHandler) GetDashboard(w http.ResponseWriter, _ *http.Request) {
	start := time.Now()
	if cached := h.s.latestDashboardJSON(); cached != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(cached)
		slog.Debug("webui: GetDashboard served from cache",
			"component", "webui",
			"duration_ms", time.Since(start).Milliseconds(),
			"bytes", len(cached))
		return
	}
	defer func() {
		slog.Debug("webui: GetDashboard computed",
			"component", "webui",
			"duration_ms", time.Since(start).Milliseconds())
	}()
	now := h.s.now()
	perLoop, total, err := h.s.cfg.Data.Summaries(now)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	recent, err := h.s.cfg.Data.RecentIssues(now, MaxRecentIssues)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	waiting, err := h.s.cfg.Data.WaitingForYou(now)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := apiv1.DashboardView{
		PerLoop:       make(map[string]apiv1.SummaryView, len(perLoop)),
		Total:         toAPISummaryView(total, now),
		RecentIssues:  make([]apiv1.RecentIssueRow, 0, len(recent)),
		WaitingForYou: toAPIWaitingForYouView(waiting),
	}
	for name, sv := range perLoop {
		out.PerLoop[name] = toAPISummaryView(sv, now)
	}
	for _, r := range recent {
		out.RecentIssues = append(out.RecentIssues, toAPIRecentIssueRow(r))
	}
	writeJSON(w, http.StatusOK, out)
}

// ListLoops returns every configured loop.
func (h *apiHandler) ListLoops(w http.ResponseWriter, _ *http.Request) {
	loops, err := h.s.cfg.Data.Loops()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]apiv1.LoopView, 0, len(loops))
	for _, lv := range loops {
		out = append(out, toAPILoopView(lv))
	}
	writeJSON(w, http.StatusOK, out)
}

// ListLoopIssues pages through one loop's issues newest-activity-first. When
// filter query params are set the page is narrowed *before* pagination, so
// totalIssues reports the matching count (not the unbounded loop size) and
// the SPA's "load more" maths continues to work under a filter (issue #541).
func (h *apiHandler) ListLoopIssues(w http.ResponseWriter, _ *http.Request, loop apiv1.LoopName, params apiv1.ListLoopIssuesParams) {
	// Wall-clock instrumentation for issue #967. This endpoint reads *every*
	// issue in the loop (not just the requested window) before paginating, so
	// it is the suspect behind the slow /loops/:name page. The per-phase
	// numbers land both in a Server-Timing response header — visible in the
	// browser's DevTools → Network without daemon access — and in a Debug log
	// line for operators watching stdout. "measure, don't guess".
	start := time.Now()
	offset := 0
	limit := DefaultIssuePageSize
	if params.Offset != nil {
		offset = int(*params.Offset)
	}
	if params.Limit != nil {
		limit = int(*params.Limit)
	}
	filter, err := issueFilterFromParams(params)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	now := h.s.now()
	issues, total, wt, err := h.s.cfg.Data.issuesWindowTimed(loop, offset, limit, now, filter)
	if errors.Is(err, fs.ErrNotExist) {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("loop %q not found", loop))
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	enrichStart := time.Now()
	ciGates := h.s.cfg.Data.ciGatesFor(loop)
	agentLabels := h.s.cfg.Data.agentLabelsForLoop(loop)
	out := make([]apiv1.IssueView, 0, len(issues))
	for _, iv := range issues {
		out = append(out, toAPIIssueView(iv, ciGates[iv.Prompt], agentLabels))
	}
	enrich := time.Since(enrichStart)

	// Marshal explicitly (rather than via writeJSON) so the encode cost is a
	// timed phase too and so the Server-Timing header can be set before the
	// body is written.
	marshalStart := time.Now()
	body, err := json.Marshal(apiv1.IssuesPage{
		Issues:      out,
		TotalIssues: int32(total),
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	marshal := time.Since(marshalStart)
	elapsed := time.Since(start)

	w.Header().Set("Server-Timing", serverTiming(
		timing{"total", elapsed},
		timing{"issues_read", wt.Issues.Total},
		timing{"filter", wt.Filter},
		timing{"enrich", enrich},
		timing{"marshal", marshal},
	))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)

	slog.Debug("webui: ListLoopIssues served",
		"component", "webui",
		"loop", loop,
		"offset", offset,
		"limit", limit,
		"filter_set", !filter.IsZero(),
		"total_matched", total,
		"returned", len(out),
		"issues_read_ms", wt.Issues.Total.Milliseconds(),
		"read_issues_max_ms", wt.Issues.ReadIssuesMax.Milliseconds(),
		"slowest_issue", wt.Issues.SlowestIssue,
		"filter_ms", wt.Filter.Milliseconds(),
		"enrich_ms", enrich.Milliseconds(),
		"marshal_ms", marshal.Milliseconds(),
		"bytes", len(body),
		"duration_ms", elapsed.Milliseconds())
}

// timing is one Server-Timing metric: a name and the duration it took.
type timing struct {
	name string
	d    time.Duration
}

// serverTiming renders the Server-Timing response-header value from a list of
// name/duration metrics, e.g. "total;dur=12.3, issues_read;dur=8.1". Durations
// are millisecond-with-tenths, the unit browsers show in DevTools. See #967.
func serverTiming(metrics ...timing) string {
	parts := make([]string, 0, len(metrics))
	for _, m := range metrics {
		parts = append(parts, fmt.Sprintf("%s;dur=%.1f", m.name, float64(m.d.Microseconds())/1000))
	}
	return strings.Join(parts, ", ")
}

// issueFilterFromParams maps the parsed query parameters onto an IssueFilter,
// rejecting bad wait-state values with a 400 so the SPA can surface the
// offending input instead of seeing it silently dropped.
func issueFilterFromParams(params apiv1.ListLoopIssuesParams) (IssueFilter, error) {
	f := IssueFilter{}
	if params.Q != nil {
		f.Query = strings.TrimSpace(*params.Q)
	}
	if params.Wait != nil {
		for _, raw := range *params.Wait {
			w, ok := ParseWaitState(string(raw))
			if !ok {
				return IssueFilter{}, fmt.Errorf("unknown wait state %q", raw)
			}
			f.Waits = append(f.Waits, w)
		}
	}
	if params.Label != nil {
		for _, l := range *params.Label {
			if l == "" {
				continue
			}
			f.Labels = append(f.Labels, l)
		}
	}
	if params.HasPR != nil {
		b := *params.HasPR
		f.HasPR = &b
	}
	if params.AgeMinSeconds != nil && *params.AgeMinSeconds > 0 {
		f.AgeMin = time.Duration(*params.AgeMinSeconds) * time.Second
	}
	if params.AgeMaxSeconds != nil && *params.AgeMaxSeconds > 0 {
		f.AgeMax = time.Duration(*params.AgeMaxSeconds) * time.Second
	}
	return f, nil
}

// GetIssue returns one issue's detail plus the first page of runs.
func (h *apiHandler) GetIssue(w http.ResponseWriter, _ *http.Request, loop apiv1.LoopName, number apiv1.IssueNumber) {
	d, err := h.s.cfg.Data.Issue(loop, int(number), h.s.now())
	if errors.Is(err, fs.ErrNotExist) {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("issue %d not found in loop %q", number, loop))
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	runs := make([]apiv1.RunView, 0, len(d.Runs))
	for _, rv := range d.Runs {
		runs = append(runs, toAPIRunView(rv))
	}
	timeline := make([]apiv1.TimelineSegment, 0, len(d.Timeline))
	for _, ts := range d.Timeline {
		timeline = append(timeline, toAPITimelineSegment(ts))
	}
	ciGates := h.s.cfg.Data.ciGatesFor(loop)
	agentLabels := h.s.cfg.Data.agentLabelsForLoop(loop)
	writeJSON(w, http.StatusOK, apiv1.IssueDetail{
		Issue:     toAPIIssueView(d.IssueView, ciGates[d.Prompt], agentLabels),
		Runs:      runs,
		TotalRuns: int32(d.TotalRuns),
		Timeline:  timeline,
	})
}

// GetPlanDiff returns the current plan-block plus the immediately-prior
// revision so the Web UI can render a before/after view (issue #593). 404 when
// the issue meta dir is missing or when the body carries no plan block yet —
// there is nothing to diff in either case.
func (h *apiHandler) GetPlanDiff(w http.ResponseWriter, _ *http.Request, loop apiv1.LoopName, number apiv1.IssueNumber) {
	diff, err := h.s.cfg.Data.PlanDiff(loop, int(number))
	if errors.Is(err, fs.ErrNotExist) {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("no plan recorded for issue %d in loop %q", number, loop))
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, apiv1.PlanDiff{
		Prev:    diff.Prev,
		Current: diff.Current,
	})
}

// GetPRDiff returns the three-dot diff of the PR associated with an issue,
// computed from the shared clone-cache without contacting the forge for the
// diff itself (issue #679). 404 when the issue has no recorded PR; 501 when
// the daemon has no PR mirror wired (e.g. read-only `serve` mode); 410 when
// the PR's head branch has been deleted on the forge and no local SHA is
// still resolvable (issue #876).
func (h *apiHandler) GetPRDiff(w http.ResponseWriter, _ *http.Request, loop apiv1.LoopName, number apiv1.IssueNumber) {
	diff, err := h.s.cfg.Data.PRDiff(loop, int(number))
	if errors.Is(err, fs.ErrNotExist) {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("no PR recorded for issue %d in loop %q", number, loop))
		return
	}
	if errors.Is(err, ErrNoPRLookup) {
		writeJSONError(w, http.StatusNotImplemented, "PR mirror not wired; cannot compute diff (read-only mode)")
		return
	}
	if errors.Is(err, ErrPRRefsGone) {
		writeJSONError(w, http.StatusGone, "PR head branch no longer exists on the forge; open the PR link to view the diff")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	files := make([]apiv1.PRDiffFile, 0, len(diff.Files))
	for _, f := range diff.Files {
		files = append(files, apiv1.PRDiffFile{
			Path:      f.Path,
			OldPath:   f.OldPath,
			Status:    f.Status,
			Additions: int32(f.Additions),
			Deletions: int32(f.Deletions),
			Binary:    f.Binary,
			Truncated: f.Truncated,
			OldText:   f.OldText,
			NewText:   f.NewText,
		})
	}
	writeJSON(w, http.StatusOK, apiv1.PRDiff{
		Number:       int32(diff.Number),
		BaseBranch:   diff.BaseBranch,
		HeadBranch:   diff.HeadBranch,
		BaseSHA:      diff.BaseSHA,
		HeadSHA:      diff.HeadSHA,
		MergeBaseSHA: diff.MergeBaseSHA,
		HtmlURL:      diff.HTMLURL,
		Files:        files,
	})
}

// ListIssueRuns pages through one issue's runs newest-first.
func (h *apiHandler) ListIssueRuns(w http.ResponseWriter, _ *http.Request, loop apiv1.LoopName, number apiv1.IssueNumber, params apiv1.ListIssueRunsParams) {
	offset := 0
	limit := DefaultRunPageSize
	if params.Offset != nil {
		offset = int(*params.Offset)
	}
	if params.Limit != nil {
		limit = int(*params.Limit)
	}
	runs, total, err := h.s.cfg.Data.IssueRuns(loop, int(number), offset, limit)
	if errors.Is(err, fs.ErrNotExist) {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("issue %d not found in loop %q", number, loop))
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]apiv1.RunView, 0, len(runs))
	for _, rv := range runs {
		out = append(out, toAPIRunView(rv))
	}
	writeJSON(w, http.StatusOK, apiv1.RunsPage{
		Runs:      out,
		TotalRuns: int32(total),
	})
}

// GetRun returns one run's parsed transcript plus its file presence flags.
func (h *apiHandler) GetRun(w http.ResponseWriter, _ *http.Request, loop apiv1.LoopName, number apiv1.IssueNumber, run apiv1.RunName) {
	d, err := h.s.cfg.Data.Run(loop, int(number), run)
	if errors.Is(err, fs.ErrNotExist) {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("run %q not found", run))
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, toAPIRunDetail(d))
}

// GetRunFile streams one whitelisted raw file from a run directory. The
// response is served inline with the file's real Content-Type so a browser
// renders it in-tab instead of triggering a download. nosniff blocks the
// browser from re-classifying agent-controlled bytes as HTML.
//
// The prompt (prompt.md) and stderr are exceptions: they are rendered into a
// styled HTML page that shares the docs-site chrome so they read nicely instead
// of as a raw dump. prompt.md is markdown, so bare URLs become clickable (#993);
// stderr is log text shown verbatim in a monospace block (#1005). goldmark's
// default renderer drops raw HTML and dangerous link schemes, and stderr's
// agent-controlled bytes are HTML-escaped, so both stay safe.
func (h *apiHandler) GetRunFile(w http.ResponseWriter, _ *http.Request, loop apiv1.LoopName, number apiv1.IssueNumber, run apiv1.RunName, file apiv1.GetRunFileParamsFile) {
	b, err := h.s.cfg.Data.RunFile(loop, int(number), run, string(file))
	if errors.Is(err, fs.ErrNotExist) {
		writeJSONError(w, http.StatusNotFound, "file not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	switch string(file) {
	case agent.PromptFile, agent.StderrFile:
		var html []byte
		if string(file) == agent.PromptFile {
			html, err = renderPromptHTML(loop, int(number), run, b)
		} else {
			html, err = renderStderrHTML(loop, int(number), run, b)
		}
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(html)
		return
	}
	w.Header().Set("Content-Type", runFileContentType(string(file)))
	w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", string(file)))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}

// runFileContentType maps an allow-listed run filename to the MIME type the
// browser should use when displaying it inline. Unknown allow-listed names
// fall back to text/plain rather than octet-stream so the browser still
// renders them in-tab. prompt.md and stderr are handled separately by
// GetRunFile (rendered to HTML), so they never reach here.
func runFileContentType(file string) string {
	switch file {
	case agent.OutputFile, loop.StartFailureFile:
		return "application/json; charset=utf-8"
	default:
		return "text/plain; charset=utf-8"
	}
}

// GetForgeAPIBudget returns the process-local view of the forge HTTP call
// rate and rate-limit headroom (issue #632). The metrics registry keeps a
// rolling window of per-minute call buckets so the SPA can render calls/hour
// and a linear exhaustion projection without depending on an external metric
// store. Serves an empty snapshot when the daemon was started without a
// registry so the SPA can render off the endpoint unconditionally.
func (h *apiHandler) GetForgeAPIBudget(w http.ResponseWriter, _ *http.Request) {
	if h.s.cfg.Metrics == nil {
		writeJSON(w, http.StatusOK, apiv1.ForgeAPIBudgetView{
			TopOps:    []apiv1.ForgeAPICallBucket{},
			TopRoutes: []apiv1.ForgeAPICallBucket{},
			TopRepos:  []apiv1.ForgeAPICallBucket{},
			Resources: []apiv1.ForgeAPIResourceBudget{},
		})
		return
	}
	snap := h.s.cfg.Metrics.ForgeAPIBudgetSnapshot(h.s.now())
	writeJSON(w, http.StatusOK, toAPIForgeAPIBudgetView(snap))
}

// toAPIForgeAPIBudgetView maps the metrics package's snapshot onto the
// spec-conformant apiv1 shape. Empty slices — never nil — so the JSON encoder
// emits `[]` for downstream clients that iterate without a null guard.
func toAPIForgeAPIBudgetView(s metrics.ForgeAPIBudget) apiv1.ForgeAPIBudgetView {
	return apiv1.ForgeAPIBudgetView{
		WindowSeconds: s.WindowSeconds,
		TotalCalls:    int64(s.TotalCalls),
		CallsPerHour:  s.CallsPerHour,
		TopOps:        toAPIForgeCallBuckets(s.TopOps),
		TopRoutes:     toAPIForgeCallBuckets(s.TopRoutes),
		TopRepos:      toAPIForgeCallBuckets(s.TopRepos),
		Resources:     toAPIForgeResourceBudgets(s.Resources),
	}
}

func toAPIForgeCallBuckets(in []metrics.ForgeAPICallBucket) []apiv1.ForgeAPICallBucket {
	out := make([]apiv1.ForgeAPICallBucket, 0, len(in))
	for _, r := range in {
		out = append(out, apiv1.ForgeAPICallBucket{Key: r.Key, Calls: int64(r.Calls)})
	}
	return out
}

func toAPIForgeResourceBudgets(in []metrics.ForgeAPIResourceBudget) []apiv1.ForgeAPIResourceBudget {
	out := make([]apiv1.ForgeAPIResourceBudget, 0, len(in))
	for _, r := range in {
		out = append(out, apiv1.ForgeAPIResourceBudget{
			Loop:                       r.Loop,
			Repo:                       r.Repo,
			Resource:                   r.Resource,
			Remaining:                  r.Remaining,
			Limit:                      r.Limit,
			Used:                       r.Used,
			CallsPerHour:               r.CallsPerHour,
			ProjectedExhaustionSeconds: r.ProjectedExhaustionSeconds,
			Warn:                       r.Warn,
		})
	}
	return out
}

// ListRateLimits returns the snapshot of currently-active forge rate-limit
// cooldowns the daemon is tracking (issue #511). Served from daemon memory
// so it keeps working while the forge is unreachable — that is the whole
// point of the indicator. An unwired tracker returns an empty list rather
// than 503 so the SPA's banner can always render off this endpoint.
func (h *apiHandler) ListRateLimits(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, h.s.rateLimitsView(h.s.now()))
}

// GetGlobalLock returns the state of the global agentloop.lock file.
func (h *apiHandler) GetGlobalLock(w http.ResponseWriter, _ *http.Request) {
	gl, err := h.s.cfg.Data.GlobalLock()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, apiv1.GlobalLockView{
		Held:  gl.Held,
		Live:  gl.Live,
		Pid:   int32(gl.PID),
		Match: gl.Match,
	})
}

// GetEvents serves the long-lived SSE event stream. Each broker event is
// framed onto the wire as `id:` / `event:` / `data:` lines per the
// text/event-stream spec; an empty `:keepalive` comment is emitted every
// SSEKeepAliveInterval so an idle stream survives reverse-proxy timeouts.
//
// The handler exits cleanly when the request context is cancelled — which is
// what `httptest.NewRecorder`, browser disconnect and `http.Server.Shutdown`
// all surface — releasing the subscriber slot so the broker map does not
// leak.
func (h *apiHandler) GetEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming not supported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	// Disable buffering on reverse proxies (nginx). Without this the client
	// only sees events after the proxy buffer fills, which defeats SSE.
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	// Initial comment line proves the stream is open and flushes the headers
	// so the EventSource readyState transitions to OPEN before the first real
	// event arrives.
	_, _ = io.WriteString(w, ": connected\n\n")
	flusher.Flush()

	sub := h.s.broker.Subscribe()
	defer h.s.broker.Unsubscribe(sub)

	keepalive := time.NewTicker(SSEKeepAliveInterval)
	defer keepalive.Stop()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-sub.C:
			if _, err := fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", ev.ID, ev.Name, ev.Data); err != nil {
				return
			}
			flusher.Flush()
		case <-keepalive.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// ListPendingPasskeys returns the passkey registrations awaiting approval.
func (h *apiHandler) ListPendingPasskeys(w http.ResponseWriter, _ *http.Request) {
	pending, err := h.s.cfg.Store.ListPending()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]apiv1.PendingPasskey, 0, len(pending))
	for _, p := range pending {
		out = append(out, apiv1.PendingPasskey{
			Username:    p.User.Name,
			DisplayName: p.User.DisplayName,
			CreatedAt:   p.CreatedAt,
			RemoteAddr:  p.RemoteAddr,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// ListApprovedPasskeys returns approved Web UI users.
func (h *apiHandler) ListApprovedPasskeys(w http.ResponseWriter, _ *http.Request) {
	users, err := h.s.cfg.Store.ListUsers()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]apiv1.ApprovedPasskey, 0, len(users))
	for _, u := range users {
		out = append(out, toAPIApprovedPasskey(u))
	}
	writeJSON(w, http.StatusOK, out)
}

// ApprovePendingPasskey promotes a pending registration to an approved user.
func (h *apiHandler) ApprovePendingPasskey(w http.ResponseWriter, _ *http.Request, username apiv1.Username) {
	if err := store.ValidateUsername(username); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	u, err := h.s.cfg.Store.Approve(username)
	if errors.Is(err, fs.ErrNotExist) {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("no pending registration for %q", username))
		return
	}
	if err != nil {
		// Store.Approve returns a generic error when the username already
		// belongs to an approved user — map that to 409 per the spec; anything
		// else is internal (read/write failure on the on-disk store).
		if strings.Contains(err.Error(), "already exists") {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, toAPIApprovedPasskey(u))
}

// RejectPendingPasskey deletes a pending registration. The signed-in
// operator cannot reject themselves — the rule guards a fresh second-device
// registration from being torn down by mistake (or by a hand-crafted request).
func (h *apiHandler) RejectPendingPasskey(w http.ResponseWriter, r *http.Request, username apiv1.Username) {
	if err := store.ValidateUsername(username); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	self, _ := h.authenticatedUser(r)
	if username == self {
		writeJSONError(w, http.StatusForbidden, "cannot reject your own registration")
		return
	}
	if err := h.s.cfg.Store.RejectPending(username); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("no pending registration for %q", username))
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// authenticatedUser is a tiny shim used by handlers that need the caller's
// username after apiAuth has already validated the session. Going through the
// server keeps the cookie-or-Bearer logic in one place.
func (h *apiHandler) authenticatedUser(r *http.Request) (string, bool) {
	return h.s.authenticatedUser(r)
}

// Conversion helpers from the on-disk webui types onto the apiv1.* shapes.
// The width changes (int → int32, time.Duration → seconds) are forced by the
// OpenAPI integer/format declarations; nil-vs-empty-slice normalisation is
// forced by JSON marshalling (a required array must encode as `[]`, never
// `null`).

func toAPILoopView(v LoopView) apiv1.LoopView {
	prompts := v.Prompts
	if prompts == nil {
		prompts = []string{}
	}
	return apiv1.LoopView{
		Name:              v.Name,
		RepoURL:           v.RepoURL,
		Prompts:           prompts,
		WebhookConfigured: v.WebhookConfigured,
		WebhookReason:     v.WebhookReason,
	}
}

// bodyPreviewMaxRunes caps the one-line preview carried on apiv1.IssueView.
// 140 matches what the SPA used to truncate to client-side, so moving the work
// to the server does not change what a loop-view row renders.
const bodyPreviewMaxRunes = 140

// bodyPreview reduces an issue body to the single line the loop-view row shows:
// the first non-empty line that is not an HTML comment, with leading markdown
// heading/quote/list markers stripped, capped at bodyPreviewMaxRunes.
//
// This is a port of the bodyPreview() the SPA ran over the full body it used to
// receive (frontend/src/routes/LoopIssues.svelte), moved server-side so a row
// no longer needs the whole plan markdown to render a one-line label
// (issue #1451).
//
// Two deliberate differences from the TypeScript it replaces, both of which a
// reviewer should see rather than discover:
//
//   - Truncation counts RUNES where the TypeScript counted UTF-16 code units.
//     Slicing bytes or code units can split a multi-byte character and emit
//     invalid UTF-8 into the JSON payload.
//   - A line that is ONLY markers (a "---" horizontal rule, a bare "#") no
//     longer blanks the preview. The TypeScript picked the first non-empty
//     line, stripped its markers, and returned the empty result; this skips to
//     the next line with prose on it. Agent-written plans do open with a rule
//     often enough that the old behaviour showed an empty preview for them.
//   - Whitespace trimming follows Go's unicode.IsSpace rather than JavaScript's
//     String.trim(). The two disagree on exactly two code points: U+FEFF
//     (ZWNBSP) which JS trims and Go does not, and U+0085 (NEL) which Go trims
//     and JS does not. Both only matter for a body whose first line consists of
//     one of them, which is why this is noted rather than worked around.
func bodyPreview(body string) string {
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "<!--") {
			continue
		}
		line = strings.TrimLeft(line, "#>-*")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// Cut at 137 and append one ellipsis rune, so a truncated preview is
		// 138 runes. The 137 is inherited from the TypeScript, which appended a
		// three-character "..." before it became a single U+2026; kept so the
		// rendered width does not change.
		//
		// Walks rune boundaries instead of building []rune(line): a single-line
		// machine-written paragraph can be tens of kilobytes, and converting it
		// whole would allocate 4 bytes per rune on a path the event poller runs
		// for every issue -- the same waste this function exists to remove.
		cut, n := -1, 0
		for i := range line {
			if n == bodyPreviewMaxRunes-3 {
				cut = i
			}
			n++
			if n > bodyPreviewMaxRunes {
				return line[:cut] + "\u2026"
			}
		}
		return line
	}
	return ""
}

func toAPIIssueView(v IssueView, ciGateLabel string, agentLabels map[string]bool) apiv1.IssueView {
	labels := v.Labels
	if labels == nil {
		labels = []string{}
	}
	var blockedUntil *time.Time
	if !v.BlockedUntil.IsZero() {
		t := v.BlockedUntil.UTC()
		blockedUntil = &t
	}
	return apiv1.IssueView{
		Number:                 int32(v.Number),
		Prompt:                 v.Prompt,
		Title:                  v.Title,
		Labels:                 labels,
		Body:                   v.Body,
		BodyPreview:            bodyPreview(v.Body),
		HasLock:                v.HasLock,
		LockLive:               v.LockLive,
		LockPID:                int32(v.LockPID),
		LockMatch:              v.LockMatch,
		LatestRun:              v.LatestRun,
		LatestRunStart:         v.LatestRunStart,
		HasLatestRun:           v.HasLatestRun,
		Result:                 toAPIRunResult(v.Result),
		RateLimitCount:         int32(v.RateLimitCount),
		RateLimitMax:           int32(v.RateLimitMax),
		RateLimitWindowSeconds: int64(v.RateLimitWindow / time.Second),
		IssueURL:               v.IssueURL,
		PlanPRNumber:           int32(v.PlanPRNumber),
		PlanPRURL:              v.PlanPRURL,
		PlanPRState:            apiv1.IssueViewPlanPRState(v.PlanPRState),
		CodePRNumber:           int32(v.CodePRNumber),
		CodePRURL:              v.CodePRURL,
		CodePRState:            apiv1.IssueViewCodePRState(v.CodePRState),
		CodePRCIStatus:         apiv1.IssueViewCodePRCIStatus(v.CodePRCIStatus),
		OpenQuestions:          v.OpenQuestions,
		PlanDefect:             v.PlanDefect,
		HasPlanDiff:            v.HasPlanDiff,
		HasSession:             v.HasSession,
		Stub:                   v.Stub,
		BlockedReason:          v.BlockedReason,
		BlockedDetail:          v.BlockedDetail,
		BlockedUntil:           blockedUntil,
		WaitState:              apiv1.IssueViewWaitState(ClassifyWait(v, ciGateLabel, agentLabels)),
		Closed:                 v.Closed,
		SupervisorReason:       v.SupervisorReason,
	}
}

func toAPIRecentIssueRow(r RecentIssueRow) apiv1.RecentIssueRow {
	var blockedUntil *time.Time
	if !r.BlockedUntil.IsZero() {
		t := r.BlockedUntil.UTC()
		blockedUntil = &t
	}
	return apiv1.RecentIssueRow{
		Loop:           r.Loop,
		Number:         int32(r.Number),
		Title:          r.Title,
		Prompt:         r.Prompt,
		IssueURL:       r.IssueURL,
		LatestRunStart: r.LatestRunStart,
		WaitState:      apiv1.RecentIssueRowWaitState(r.WaitState),
		Stub:           r.Stub,
		PlanPRNumber:   int32(r.PlanPRNumber),
		PlanPRURL:      r.PlanPRURL,
		PlanPRState:    apiv1.RecentIssueRowPlanPRState(r.PlanPRState),
		CodePRNumber:   int32(r.CodePRNumber),
		CodePRURL:      r.CodePRURL,
		CodePRState:    apiv1.RecentIssueRowCodePRState(r.CodePRState),
		BlockedReason:  r.BlockedReason,
		BlockedDetail:  r.BlockedDetail,
		BlockedUntil:   blockedUntil,
	}
}

func toAPIWaitingForYouView(v WaitingForYouView) apiv1.WaitingForYouView {
	out := apiv1.WaitingForYouView{
		NeedSupervisor: toAPIWaitingRows(v.NeedSupervisor),
		PrsReady:       toAPIWaitingRows(v.PRsReady),
		WaitingHuman:   toAPIWaitingRows(v.WaitingHuman),
		Counts:         make(map[string]int32, len(v.Counts)),
		Total:          int32(v.Total),
	}
	for loop, n := range v.Counts {
		out.Counts[loop] = int32(n)
	}
	return out
}

// toAPIWaitingRows maps a section slice, always returning a non-nil slice so
// the JSON payload carries `[]` (matching the required schema) rather than
// `null` for an empty section.
func toAPIWaitingRows(rows []WaitingRow) []apiv1.WaitingRow {
	out := make([]apiv1.WaitingRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, apiv1.WaitingRow{
			Loop:           r.Loop,
			Number:         int32(r.Number),
			Title:          r.Title,
			Prompt:         r.Prompt,
			IssueURL:       r.IssueURL,
			WaitState:      apiv1.WaitingRowWaitState(r.WaitState),
			LatestRunStart: r.LatestRunStart,
			HasLatestRun:   r.HasLatestRun,
			PlanPRNumber:   int32(r.PlanPRNumber),
			PlanPRURL:      r.PlanPRURL,
			PlanPRState:    apiv1.WaitingRowPlanPRState(r.PlanPRState),
			CodePRNumber:   int32(r.CodePRNumber),
			CodePRURL:      r.CodePRURL,
			CodePRState:    apiv1.WaitingRowCodePRState(r.CodePRState),
		})
	}
	return out
}

func toAPIRunResult(r *agent.Result) *apiv1.RunResult {
	if r == nil {
		return nil
	}
	return &apiv1.RunResult{
		Success:           r.Success,
		StopReason:        r.StopReason,
		ErrorMessage:      r.ErrorMessage,
		ErrorKind:         r.ErrorKind,
		Text:              r.Text,
		Route:             r.Route,
		Crashed:           r.Crashed,
		InputTokens:       int32(r.InputTokens),
		OutputTokens:      int32(r.OutputTokens),
		CachedReadTokens:  int64(r.CachedReadTokens),
		CachedWriteTokens: int64(r.CachedWriteTokens),
		TotalTokens:       int64(r.TotalTokens),
		ContextUsed:       int32(r.ContextUsed),
		ContextSize:       int32(r.ContextSize),
		CostUSD:           r.CostUSD,
		Model:             r.Model,
	}
}

func toAPIRunView(v RunView) apiv1.RunView {
	return apiv1.RunView{
		Name:     v.Name,
		Id:       v.ID,
		Start:    v.Start,
		Result:   toAPIRunResult(v.Result),
		LoopName: v.LoopName,
		IssueNum: int32(v.IssueNum),
		Expanded: v.Expanded,
		Account:  v.Account,
	}
}

func toAPITimelineSegment(s TimelineSegment) apiv1.TimelineSegment {
	return apiv1.TimelineSegment{
		From:            s.From,
		To:              s.To,
		DurationSeconds: s.DurationSeconds,
		Reason:          apiv1.TimelineSegmentReason(s.Reason),
		FromEvent:       toAPITimelineEvent(s.FromEvent),
		ToEvent:         toAPITimelineEvent(s.ToEvent),
	}
}

func toAPITimelineEvent(e TimelineEvent) apiv1.TimelineEvent {
	return apiv1.TimelineEvent{
		Kind:    apiv1.TimelineEventKind(e.Kind),
		At:      e.At,
		Label:   e.Label,
		RunName: e.RunName,
		Success: e.Success,
	}
}

func toAPIRunDetail(d *RunDetail) apiv1.RunDetail {
	rd := apiv1.RunDetail{
		LoopName:           d.LoopName,
		IssueNum:           int32(d.IssueNum),
		Name:               d.Name,
		Start:              d.Start,
		Agent:              d.Agent,
		Vendor:             d.Vendor,
		RequestedModel:     d.RequestedModel,
		Account:            d.Account,
		Result:             toAPIRunResult(d.Result),
		Transcript:         toAPITranscript(d.Transcript),
		HasOutput:          d.HasOutput,
		HasPrompt:          d.HasPrompt,
		HasStderr:          d.HasStderr,
		StderrTail:         d.StderrTail,
		StderrTruncated:    d.StderrTruncated,
		HasPodLog:          d.HasPodLog,
		PodLogTail:         d.PodLogTail,
		PodLogTruncated:    d.PodLogTruncated,
		HasPodEvents:       d.HasPodEvents,
		PodEventsTail:      d.PodEventsTail,
		PodEventsTruncated: d.PodEventsTruncated,
	}
	if d.StartFailure != nil {
		rd.StartFailure = &apiv1.StartFailureView{
			EndTime:      d.StartFailure.EndTime,
			Reason:       d.StartFailure.Reason,
			Message:      d.StartFailure.Message,
			AgentStarted: d.StartFailure.AgentStarted,
			Timeout:      d.StartFailure.Timeout,
			Kind:         d.StartFailure.Kind,
		}
	}
	return rd
}

func toAPITranscript(t agent.Transcript) apiv1.Transcript {
	entries := make([]apiv1.TranscriptEntry, 0, len(t.Entries))
	for _, e := range t.Entries {
		entries = append(entries, apiv1.TranscriptEntry{
			Kind:   apiv1.TranscriptEntryKind(e.Kind),
			Text:   e.Text,
			Tool:   e.Tool,
			Status: e.Status,
			ToolID: e.ToolID,
			Title:  e.Title,
			Input:  e.Input,
			Output: e.Output,
		})
	}
	return apiv1.Transcript{
		Entries:           entries,
		InputTokens:       int32(t.InputTokens),
		OutputTokens:      int32(t.OutputTokens),
		CachedReadTokens:  int64(t.CachedReadTokens),
		CachedWriteTokens: int64(t.CachedWriteTokens),
		TotalTokens:       int64(t.TotalTokens),
		ContextUsed:       int32(t.ContextUsed),
		ContextSize:       int32(t.ContextSize),
		CostUSD:           t.CostUSD,
		StopReason:        t.StopReason,
		ErrorMessage:      t.ErrorMessage,
		ErrorKind:         t.ErrorKind,
		Success:           t.Success,
		Truncated:         t.Truncated,
		BytesRead:         int64(t.BytesRead),
	}
}

func toAPISummaryView(s SummaryView, now time.Time) apiv1.SummaryView {
	badge := s.Badge(now)
	return apiv1.SummaryView{
		Total:          int32(s.Total),
		Running:        int32(s.Running),
		StaleLocks:     int32(s.StaleLocks),
		AwaitingCI:     int32(s.AwaitingCI),
		Failed24h:      int32(s.Failed24h),
		Done:           int32(s.Done),
		LatestRunStart: s.LatestRunStart,
		Health:         apiv1.SummaryViewHealth(s.Health()),
		Badge: apiv1.LoopBadge{
			Kind:  apiv1.LoopBadgeKind(badge.Kind),
			Count: int32(badge.Count),
		},
	}
}

func toAPITokenStatsView(s TokenStatsView) apiv1.TokenStatsView {
	rows := make([]apiv1.TokenIssueRow, 0, len(s.TopIssues))
	for _, r := range s.TopIssues {
		rows = append(rows, apiv1.TokenIssueRow{
			Number:           int32(r.Number),
			Title:            r.Title,
			InputTokens:      r.InputTokens,
			OutputTokens:     r.OutputTokens,
			CachedReadTokens: r.CachedReadTokens,
			RunCount:         int32(r.RunCount),
		})
	}
	tl := make([]apiv1.TokenDayBucket, 0, len(s.Timeline))
	for _, b := range s.Timeline {
		tl = append(tl, apiv1.TokenDayBucket{
			Date:             b.Date,
			InputTokens:      b.InputTokens,
			OutputTokens:     b.OutputTokens,
			CachedReadTokens: b.CachedReadTokens,
		})
	}
	return apiv1.TokenStatsView{
		DaysWindow:       int32(s.DaysWindow),
		TotalInput:       s.TotalInput,
		TotalOutput:      s.TotalOutput,
		TotalCachedRead:  s.TotalCachedRead,
		TotalCachedWrite: s.TotalCachedWrite,
		TotalRuns:        int32(s.TotalRuns),
		TopIssues:        rows,
		Timeline:         tl,
	}
}

func toAPIRunCostStatsView(s RunCostStatsView) apiv1.RunCostStatsView {
	rows := make([]apiv1.RunCostRow, 0, len(s.TopRuns))
	for _, r := range s.TopRuns {
		rows = append(rows, apiv1.RunCostRow{
			LoopName:        r.LoopName,
			IssueNumber:     int32(r.IssueNumber),
			IssueTitle:      r.IssueTitle,
			Phase:           r.Phase,
			RunName:         r.RunName,
			StartTime:       r.StartTime,
			DurationSeconds: r.DurationSeconds,
			InputTokens:     r.InputTokens,
			OutputTokens:    r.OutputTokens,
			CostUSD:         r.CostUSD,
		})
	}
	byLoop := make([]apiv1.RunCostGroup, 0, len(s.ByLoop))
	for _, g := range s.ByLoop {
		byLoop = append(byLoop, toAPIRunCostGroup(g))
	}
	byPhase := make([]apiv1.RunCostGroup, 0, len(s.ByPhase))
	for _, g := range s.ByPhase {
		byPhase = append(byPhase, toAPIRunCostGroup(g))
	}
	byIssue := make([]apiv1.RunCostIssueGroup, 0, len(s.ByIssue))
	for _, g := range s.ByIssue {
		byIssue = append(byIssue, apiv1.RunCostIssueGroup{
			LoopName:             g.LoopName,
			IssueNumber:          int32(g.IssueNumber),
			IssueTitle:           g.IssueTitle,
			Runs:                 int32(g.Runs),
			InputTokens:          g.InputTokens,
			OutputTokens:         g.OutputTokens,
			CostUSD:              g.CostUSD,
			TotalDurationSeconds: g.TotalDurationSeconds,
		})
	}
	tl := make([]apiv1.RunCostDayBucket, 0, len(s.Timeline))
	for _, b := range s.Timeline {
		tl = append(tl, apiv1.RunCostDayBucket{
			Date:                 b.Date,
			Runs:                 int32(b.Runs),
			InputTokens:          b.InputTokens,
			OutputTokens:         b.OutputTokens,
			CostUSD:              b.CostUSD,
			TotalDurationSeconds: b.TotalDurationSeconds,
		})
	}
	return apiv1.RunCostStatsView{
		DaysWindow:           int32(s.DaysWindow),
		TotalInput:           s.TotalInput,
		TotalOutput:          s.TotalOutput,
		TotalCostUSD:         s.TotalCostUSD,
		TotalDurationSeconds: s.TotalDurationSeconds,
		TotalRuns:            int32(s.TotalRuns),
		FailedCostUSD:        s.FailedCostUSD,
		FailedRuns:           int32(s.FailedRuns),
		TopRuns:              rows,
		ByLoop:               byLoop,
		ByPhase:              byPhase,
		ByIssue:              byIssue,
		Timeline:             tl,
	}
}

func toAPIRunCostGroup(g RunCostGroup) apiv1.RunCostGroup {
	return apiv1.RunCostGroup{
		Key:                  g.Key,
		Runs:                 int32(g.Runs),
		InputTokens:          g.InputTokens,
		OutputTokens:         g.OutputTokens,
		CostUSD:              g.CostUSD,
		TotalDurationSeconds: g.TotalDurationSeconds,
	}
}

func toAPIApprovedPasskey(u *store.User) apiv1.ApprovedPasskey {
	return apiv1.ApprovedPasskey{
		Username:        u.Name,
		DisplayName:     u.DisplayName,
		CreatedAt:       u.CreatedAt,
		CredentialCount: int32(len(u.Credentials)),
	}
}
