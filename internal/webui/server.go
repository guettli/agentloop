package webui

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/buildinfo"
	"github.com/guettli/agentloop/internal/metrics"
	"github.com/guettli/agentloop/internal/webui/store"
)

//go:embed templates/*.html
var templatesFS embed.FS

// SessionCookie is the cookie name carrying the authenticated session token.
const SessionCookie = "agentloop_session"

// TransientCookie is the cookie name carrying the in-flight WebAuthn ceremony
// id (registration or login).
const TransientCookie = "agentloop_webauthn"

// SessionTTL is the default authenticated-session lifetime.
const SessionTTL = 24 * time.Hour

// TransientTTL bounds how long a WebAuthn ceremony challenge stays valid.
const TransientTTL = 5 * time.Minute

// Config configures a Server.
type Config struct {
	// RPID is the Relying Party ID — the effective domain the UI is served
	// from (e.g. "agentloop.example.com" or "localhost"). Required.
	RPID string

	// RPDisplayName is shown by the platform's passkey UI.
	RPDisplayName string

	// Origins is the set of allowed browser origins (e.g.
	// "https://agentloop.example.com", "http://localhost:8080"). Required.
	Origins []string

	// Data exposes loop/loop-data read helpers.
	Data *Data

	// Store persists users, sessions and transient ceremony data.
	Store *store.Store

	// OnWebhook is invoked when a verified, relevant forge webhook arrives
	// for the named loop. Nil disables webhook receipt: POST /webhooks/<loop>
	// then returns HTTP 503. The handler executes the callback synchronously
	// before responding 202, so the callback must not block (it is meant to
	// be a non-blocking "wake the tick loop" channel send).
	OnWebhook func(loopName string)

	// Metrics is the shared in-memory metrics registry the daemon's tick
	// worker feeds. nil disables /metrics (the endpoint returns 503) and the
	// dashboard's Loop health panel.
	Metrics *metrics.Registry
}

// Server is the Web UI HTTP handler.
type Server struct {
	cfg       Config
	wa        *webauthn.WebAuthn
	templates *template.Template
	mux       *http.ServeMux
	now       func() time.Time
}

// New constructs a Server.
func New(cfg Config) (*Server, error) {
	if cfg.RPID == "" {
		return nil, fmt.Errorf("rp-id is required")
	}
	if len(cfg.Origins) == 0 {
		return nil, fmt.Errorf("at least one origin is required")
	}
	if cfg.Data == nil {
		return nil, fmt.Errorf("data is required")
	}
	if cfg.Store == nil {
		return nil, fmt.Errorf("store is required")
	}
	displayName := cfg.RPDisplayName
	if displayName == "" {
		displayName = "AgentLoop"
	}
	wa, err := webauthn.New(&webauthn.Config{
		RPID:          cfg.RPID,
		RPDisplayName: displayName,
		RPOrigins:     cfg.Origins,
	})
	if err != nil {
		return nil, fmt.Errorf("webauthn: %w", err)
	}
	s := &Server{cfg: cfg, wa: wa, mux: http.NewServeMux(), now: time.Now}
	// The "build" template func returns a footer-ready snapshot of the running
	// binary's version/commit/start-time. The layout pulls it via
	// {{with build}}…{{end}} so every page shows the same info without each
	// handler having to thread it through its page struct.
	tmpl, err := template.New("").Funcs(template.FuncMap{
		"build":        s.buildView,
		"relTime":      s.relTime,
		"utcStamp":     utcStamp,
		"isoStamp":     isoStamp,
		"entryBadge":   entryBadge,
		"entryLabel":   entryLabel,
		"entryPreview": entryPreview,
		"pendingCount": s.pendingCount,
		"sub":          func(a, b int) int { return a - b },
	}).ParseFS(templatesFS, "templates/*.html")
	if err != nil {
		return nil, fmt.Errorf("parse templates: %w", err)
	}
	s.templates = tmpl
	s.routes()
	return s, nil
}

// SetClock overrides time.Now for tests.
func (s *Server) SetClock(now func() time.Time) { s.now = now }

// BuildView is the footer-ready snapshot of build metadata. The fields are
// pre-formatted strings so the template can render them without extra logic.
type BuildView struct {
	Version          string
	Commit           string
	CommitShort      string
	Date             string
	GoVersion        string
	StartTime        time.Time
	StartTimeRFC     string
	StartTimeDisplay string
	UptimeDisplay    string
	Copy             string
}

// buildView returns the BuildView for the current request. It is registered as
// a template func so every page can render the footer without per-handler
// plumbing. The clock comes from s.now so tests can pin uptime deterministically.
func (s *Server) buildView() BuildView {
	i := buildinfo.Get()
	now := s.now()
	up := i.Uptime(now)
	return BuildView{
		Version:          i.Version,
		Commit:           i.Commit,
		CommitShort:      i.CommitShort,
		Date:             i.Date,
		GoVersion:        i.GoVersion,
		StartTime:        i.StartTime,
		StartTimeRFC:     i.StartTime.UTC().Format(time.RFC3339),
		StartTimeDisplay: i.StartTime.UTC().Format("2006-01-02 15:04:05 UTC"),
		UptimeDisplay:    up.String(),
		Copy:             fmt.Sprintf("%s · started %s · up %s", i.String(), i.StartTime.UTC().Format(time.RFC3339), up),
	}
}

// relTime returns a short relative-time label ("5 min ago", "yesterday")
// suitable for inline display next to timestamps. The wall-clock for now
// comes from s.now so tests can pin it. A zero time returns "".
func (s *Server) relTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := s.now().Sub(t)
	future := d < 0
	if future {
		d = -d
	}
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return plural(int(d/time.Minute), "min", future)
	case d < 24*time.Hour:
		return plural(int(d/time.Hour), "h", future)
	case d < 48*time.Hour:
		if future {
			return "tomorrow"
		}
		return "yesterday"
	case d < 7*24*time.Hour:
		return plural(int(d/(24*time.Hour)), "day", future)
	case d < 30*24*time.Hour:
		return plural(int(d/(7*24*time.Hour)), "week", future)
	default:
		return t.UTC().Format("2006-01-02")
	}
}

// plural formats a relative-time bucket with English pluralisation and the
// "ago"/"in" direction. unit is "min", "h", "day" or "week"; for "h"/"min"
// no plural-s is appended (matches "5 h ago" / "5 min ago").
func plural(n int, unit string, future bool) string {
	switch unit {
	case "h", "min":
		// no -s
	default:
		if n != 1 {
			unit += "s"
		}
	}
	if future {
		return fmt.Sprintf("in %d %s", n, unit)
	}
	return fmt.Sprintf("%d %s ago", n, unit)
}

// utcStamp is the canonical human-readable UTC form shown in tooltips.
func utcStamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02 15:04:05 UTC")
}

// isoStamp is the canonical machine-readable form used in <time datetime=…>.
// Browsers parse it for the tooltip's local-time line.
func isoStamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// entryBadge picks the Bootstrap badge colour for a transcript entry kind.
func entryBadge(kind string) string {
	switch kind {
	case agent.EntryAgentMessage:
		return "primary"
	case agent.EntryAgentThought:
		return "info"
	case agent.EntryUserMessage:
		return "secondary"
	case agent.EntryToolCall:
		return "dark"
	case agent.EntryError:
		return "danger"
	case agent.EntryResult:
		return "success"
	}
	return "secondary"
}

// entryLabel is the short human label shown inside the badge for each kind.
func entryLabel(kind string) string {
	switch kind {
	case agent.EntryAgentMessage:
		return "message"
	case agent.EntryAgentThought:
		return "thought"
	case agent.EntryUserMessage:
		return "user"
	case agent.EntryToolCall:
		return "tool"
	case agent.EntryError:
		return "error"
	case agent.EntryResult:
		return "result"
	}
	return kind
}

// entryPreview is the single-line summary shown in an entry's collapsed header
// so a 200-entry transcript is still scannable without opening every row.
func entryPreview(e agent.Entry) string {
	if e.Title != "" {
		return truncatePreview(e.Title)
	}
	if e.Text != "" {
		return truncatePreview(firstLine(e.Text))
	}
	if e.Output != "" {
		return truncatePreview(firstLine(e.Output))
	}
	if e.Input != "" {
		return truncatePreview(firstLine(e.Input))
	}
	return ""
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func truncatePreview(s string) string {
	const max = 120
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /{$}", s.requireAuth(s.handleDashboard))
	s.mux.HandleFunc("GET /loop/{name}", s.requireAuth(s.handleLoop))
	s.mux.HandleFunc("GET /loop/{name}/issues", s.requireAuth(s.handleLoopIssues))
	s.mux.HandleFunc("GET /loop/{name}/issue/{number}", s.requireAuth(s.handleIssue))
	s.mux.HandleFunc("GET /loop/{name}/issue/{number}/runs", s.requireAuth(s.handleIssueRuns))
	s.mux.HandleFunc("GET /loop/{name}/issue/{number}/run/{run}", s.requireAuth(s.handleRun))
	s.mux.HandleFunc("GET /loop/{name}/issue/{number}/run/{run}/raw/{file}", s.requireAuth(s.handleRunRaw))
	s.mux.HandleFunc("GET /loop/{name}/issue/{number}/tail", s.requireAuth(s.handleIssueTail))

	s.mux.HandleFunc("GET /admin/passkeys", s.requireAuth(s.handleAdminPasskeys))
	s.mux.HandleFunc("POST /admin/passkeys/approve", s.requireAuth(s.handleAdminPasskeyApprove))
	s.mux.HandleFunc("POST /admin/passkeys/reject", s.requireAuth(s.handleAdminPasskeyReject))

	s.mux.HandleFunc("GET /login", s.handleLoginPage)
	s.mux.HandleFunc("GET /register", s.handleRegisterPage)
	s.mux.HandleFunc("POST /logout", s.handleLogout)

	s.mux.HandleFunc("POST /auth/register/begin", s.handleRegisterBegin)
	s.mux.HandleFunc("POST /auth/register/finish", s.handleRegisterFinish)
	s.mux.HandleFunc("POST /auth/login/begin", s.handleLoginBegin)
	s.mux.HandleFunc("POST /auth/login/finish", s.handleLoginFinish)

	s.mux.HandleFunc("POST /webhooks/{loop}", s.handleWebhook)

	// /metrics is intentionally unauthenticated: Prometheus scrapers do not
	// carry session cookies. The operator binds the listener to localhost or
	// fronts it with a TLS/auth proxy (same pattern as the rest of the Web UI).
	s.mux.HandleFunc("GET /metrics", s.handleMetrics)
}

// handleMetrics serves the Prometheus text-format exposition. Returns 503 when
// the daemon did not wire a registry — that happens with `agentloop serve`
// pointing at a data dir whose daemon was not built with metrics enabled.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Metrics == nil {
		http.Error(w, "metrics are not enabled on this server", http.StatusServiceUnavailable)
		return
	}
	s.cfg.Metrics.Handler().ServeHTTP(w, r)
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// requireAuth gates a handler behind a valid session cookie. Unauthenticated
// requests are redirected to /login.
func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.currentUser(r); !ok {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		next(w, r)
	}
}

// pendingCount returns the number of pending passkey registrations awaiting
// operator approval. It is exposed as a template func so the layout can show
// an "Admin" badge on every authenticated page without each handler having to
// plumb it through. A transient I/O error returns 0 — the badge is a hint,
// not a correctness gate.
func (s *Server) pendingCount() int {
	pending, err := s.cfg.Store.ListPending()
	if err != nil {
		return 0
	}
	return len(pending)
}

func (s *Server) currentUser(r *http.Request) (string, bool) {
	c, err := r.Cookie(SessionCookie)
	if err != nil {
		return "", false
	}
	sess, ok, err := s.cfg.Store.GetSession(c.Value, s.now())
	if err != nil || !ok {
		return "", false
	}
	return sess.Username, true
}

// pageData is the common shape passed to every layout render.
type pageData struct {
	Title string
	User  string
	Flash string
	Data  any
}

// renderPage executes the named page template inside the shared layout. Each
// page file declares a "content" template; we always render the "layout"
// template, which references {{template "content" .}}. Because all page files
// are parsed into the same template.Template, the last parsed file's "content"
// definition wins — so before rendering we must re-parse the page we want.
func (s *Server) renderPage(w http.ResponseWriter, page string, data any) {
	clone, err := s.templates.Clone()
	if err != nil {
		log.Printf("webui: clone templates: %v", err)
		return
	}
	if _, err := clone.ParseFS(templatesFS, "templates/layout.html", "templates/"+page+".html"); err != nil {
		log.Printf("webui: re-parse %s: %v", page, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := clone.ExecuteTemplate(w, "layout", data); err != nil {
		log.Printf("webui: render %s: %v", page, err)
	}
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	loops, err := s.cfg.Data.Loops()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	lock, err := s.cfg.Data.GlobalLock()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	perLoop, total, err := s.cfg.Data.Summaries(s.now())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	username, _ := s.currentUser(r)
	s.renderPage(w, "dashboard", dashboardPage{
		Title:   "Dashboard",
		User:    username,
		Loops:   loops,
		Lock:    lock,
		Summary: total,
		PerLoop: perLoop,
		Now:     s.now(),
		Health:  s.loopHealth(),
	})
}

// loopHealth returns a per-loop view of the cumulative-since-start counters
// used by the dashboard Loop-health panel. Empty when no registry is wired
// (the template hides the panel in that case).
func (s *Server) loopHealth() []LoopHealthView {
	if s.cfg.Metrics == nil {
		return nil
	}
	snaps := s.cfg.Metrics.Snapshot()
	out := make([]LoopHealthView, 0, len(snaps))
	for _, snap := range snaps {
		out = append(out, LoopHealthView{
			Loop:             snap.Loop,
			Ticks:            snap.Ticks,
			Errors:           snap.Errors,
			Started:          snap.Counters["agentloop_tick_started_total"],
			FinishedOK:       snap.Counters["agentloop_tick_finished_ok_total"],
			FinishedFail:     snap.Counters["agentloop_tick_finished_fail_total"],
			Merged:           snap.Counters["agentloop_tick_merged_total"],
			RateLimited:      snap.Counters["agentloop_tick_rate_limited_total"],
			Skipped:          snap.Counters["agentloop_tick_skipped_total"],
			IdleAlerted:      snap.Counters["agentloop_tick_idle_alerted_total"],
			LastTickEnd:      snap.LastTickEnd,
			LastTickDuration: snap.LastTickDuration,
		})
	}
	return out
}

// LoopHealthView is one row in the dashboard Loop-health card. Numbers are
// cumulative since the daemon started so the dashboard answers "is anything
// happening at all?" without needing the operator to wire a Prometheus scraper.
type LoopHealthView struct {
	Loop             string
	Ticks            uint64
	Errors           uint64
	Started          uint64
	FinishedOK       uint64
	FinishedFail     uint64
	Merged           uint64
	RateLimited      uint64
	Skipped          uint64
	IdleAlerted      uint64
	LastTickEnd      time.Time
	LastTickDuration time.Duration
}

// DurationDisplay formats the last-tick duration for the dashboard cell.
func (v LoopHealthView) DurationDisplay() string {
	if v.LastTickDuration <= 0 {
		return "—"
	}
	if v.LastTickDuration < time.Second {
		return v.LastTickDuration.Round(time.Millisecond).String()
	}
	return v.LastTickDuration.Round(10 * time.Millisecond).String()
}

type dashboardPage struct {
	Title   string
	User    string
	Flash   string
	Loops   []LoopView
	Lock    GlobalLockView
	Summary SummaryView
	PerLoop map[string]SummaryView
	// Now is the wall clock at request time; the dashboard template passes it
	// into SummaryView.Badge so "stale" is computed against the same instant
	// the rest of the page sees.
	Now    time.Time
	Health []LoopHealthView
}

type loopPage struct {
	Title   string
	User    string
	Flash   string
	Loop    *loopHeader
	Issues  []IssueView
	Summary SummaryView
}

type loopHeader struct {
	Name   string
	Config struct{ RepoURL string }
}

type issuePage struct {
	Title    string
	User     string
	Flash    string
	LoopName string
	Detail   *IssueDetail
}

// runsBatchPage is the payload for the lazily-loaded "show older runs"
// partial. NextOffset is where the next batch would start, and Remaining is
// how many runs are left to load after this batch — when zero the template
// emits an out-of-band marker that removes the "show older runs" button.
type runsBatchPage struct {
	LoopName   string
	Number     int
	Runs       []RunView
	NextOffset int
	Remaining  int
}

type runPage struct {
	Title    string
	User     string
	Flash    string
	LoopName string
	IssueNum int
	Run      *RunDetail
}

func (s *Server) handleLoop(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	l, err := s.cfg.Data.FindLoop(name)
	if errors.Is(err, fs.ErrNotExist) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	issues, err := s.cfg.Data.Issues(name, s.now())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	summary := summarize(issues, ciGateByPrompt(l.Prompts), s.now())
	summary.Total = len(issues)
	username, _ := s.currentUser(r)
	hdr := &loopHeader{Name: l.Name}
	hdr.Config.RepoURL = l.Config.RepoURL
	s.renderPage(w, "loop", loopPage{Title: l.Name, User: username, Loop: hdr, Issues: issues, Summary: summary})
}

// handleLoopIssues serves the htmx partial that refreshes the issues table.
func (s *Server) handleLoopIssues(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	l, err := s.cfg.Data.FindLoop(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	issues, err := s.cfg.Data.Issues(name, s.now())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	summary := summarize(issues, ciGateByPrompt(l.Prompts), s.now())
	summary.Total = len(issues)
	hdr := &loopHeader{Name: name}
	clone, err := s.templates.Clone()
	if err != nil {
		log.Printf("webui: clone templates for partial: %v", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := clone.ExecuteTemplate(w, "issues-table", loopPage{
		Loop: hdr, Issues: issues, Summary: summary,
	}); err != nil {
		log.Printf("webui: render issues partial: %v", err)
	}
}

func (s *Server) handleIssue(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	n, err := strconv.Atoi(r.PathValue("number"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	detail, err := s.cfg.Data.Issue(name, n, s.now())
	if errors.Is(err, fs.ErrNotExist) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	username, _ := s.currentUser(r)
	s.renderPage(w, "issue", issuePage{
		Title: fmt.Sprintf("Issue #%d", n), User: username, LoopName: name, Detail: detail,
	})
}

// handleIssueRuns serves the htmx partial that appends an older batch of
// runs to the issue detail page. The response is the "runs-batch" template:
// a sequence of accordion items plus an OOB marker that either updates or
// removes the "show older runs" button. See #141.
func (s *Server) handleIssueRuns(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	n, err := strconv.Atoi(r.PathValue("number"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	offset, _ := strconv.Atoi(q.Get("offset"))
	if offset < 0 {
		offset = 0
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = MaxRunPageSize
	}
	runs, total, err := s.cfg.Data.IssueRuns(name, n, offset, limit)
	if errors.Is(err, fs.ErrNotExist) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	nextOffset := offset + len(runs)
	remaining := total - nextOffset
	if remaining < 0 {
		remaining = 0
	}
	clone, err := s.templates.Clone()
	if err != nil {
		log.Printf("webui: clone templates for runs partial: %v", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := clone.ExecuteTemplate(w, "runs-batch", runsBatchPage{
		LoopName:   name,
		Number:     n,
		Runs:       runs,
		NextOffset: nextOffset,
		Remaining:  remaining,
	}); err != nil {
		log.Printf("webui: render runs partial: %v", err)
	}
}

func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	n, err := strconv.Atoi(r.PathValue("number"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	runName := r.PathValue("run")
	rd, err := s.cfg.Data.Run(name, n, runName)
	if errors.Is(err, fs.ErrNotExist) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	username, _ := s.currentUser(r)
	s.renderPage(w, "run", runPage{
		Title:    fmt.Sprintf("Run %s", rd.Name),
		User:     username,
		LoopName: name,
		IssueNum: n,
		Run:      rd,
	})
}

func (s *Server) handleRunRaw(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	n, err := strconv.Atoi(r.PathValue("number"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	data, err := s.cfg.Data.RunFile(name, n, r.PathValue("run"), r.PathValue("file"))
	if errors.Is(err, fs.ErrNotExist) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(data)
}

// adminPasskeysPage is the data shape for /admin/passkeys.
type adminPasskeysPage struct {
	Title   string
	User    string
	Flash   string
	Pending []*store.Pending
	Users   []*store.User
	// Self is the username of the signed-in operator. The reject button is
	// suppressed for a row matching Self so the operator cannot lock themselves
	// out by rejecting a fresh second-device registration under their own name.
	Self string
}

func (s *Server) handleAdminPasskeys(w http.ResponseWriter, r *http.Request) {
	username, _ := s.currentUser(r)
	pending, err := s.cfg.Store.ListPending()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	users, err := s.cfg.Store.ListUsers()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.renderPage(w, "admin_passkeys", adminPasskeysPage{
		Title:   "Passkeys",
		User:    username,
		Pending: pending,
		Users:   users,
		Self:    username,
	})
}

// renderPendingPartial writes the htmx swap target for the pending table.
// Called by approve and reject after they mutate the store so the row the
// operator clicked disappears (or, on error, the table stays consistent).
func (s *Server) renderPendingPartial(w http.ResponseWriter, self string) {
	pending, err := s.cfg.Store.ListPending()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	clone, err := s.templates.Clone()
	if err != nil {
		log.Printf("webui: clone templates for partial: %v", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := clone.ExecuteTemplate(w, "pending-table", adminPasskeysPage{
		Pending: pending, Self: self,
	}); err != nil {
		log.Printf("webui: render pending partial: %v", err)
	}
}

func (s *Server) handleAdminPasskeyApprove(w http.ResponseWriter, r *http.Request) {
	self, _ := s.currentUser(r)
	name := strings.TrimSpace(r.PostFormValue("username"))
	if err := store.ValidateUsername(name); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if _, err := s.cfg.Store.Approve(name); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			http.Error(w, fmt.Sprintf("no pending registration for %q", name), http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.renderPendingPartial(w, self)
}

func (s *Server) handleAdminPasskeyReject(w http.ResponseWriter, r *http.Request) {
	self, _ := s.currentUser(r)
	name := strings.TrimSpace(r.PostFormValue("username"))
	if err := store.ValidateUsername(name); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Guard the bootstrap-operator from rejecting their own pending second
	// device. The button is hidden in the template too, but the server check
	// keeps the rule honest against a hand-crafted POST.
	if name == self {
		http.Error(w, "cannot reject your own registration", http.StatusBadRequest)
		return
	}
	if err := s.cfg.Store.RejectPending(name); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			http.Error(w, fmt.Sprintf("no pending registration for %q", name), http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.renderPendingPartial(w, self)
}
func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	username, _ := s.currentUser(r)
	s.renderPage(w, "login", pageData{Title: "Sign in", User: username})
}

func (s *Server) handleRegisterPage(w http.ResponseWriter, r *http.Request) {
	username, _ := s.currentUser(r)
	s.renderPage(w, "register", pageData{Title: "Register", User: username})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(SessionCookie); err == nil {
		_ = s.cfg.Store.DeleteSession(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: SessionCookie, Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// registerRequest is the JSON body POSTed to /auth/register/begin.
type registerRequest struct {
	Username    string `json:"username"`
	DisplayName string `json:"displayName"`
}

func (s *Server) handleRegisterBegin(w http.ResponseWriter, r *http.Request) {
	var req registerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	req.DisplayName = strings.TrimSpace(req.DisplayName)
	if err := store.ValidateUsername(req.Username); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.DisplayName == "" {
		req.DisplayName = req.Username
	}
	if _, ok, err := s.cfg.Store.GetUser(req.Username); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	} else if ok {
		http.Error(w, "username already taken", http.StatusConflict)
		return
	}
	if _, ok, err := s.cfg.Store.GetPending(req.Username); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	} else if ok {
		http.Error(w, "a registration for this username is already pending approval", http.StatusConflict)
		return
	}
	id, err := store.NewUserHandle()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	user := &store.User{
		ID: id, Name: req.Username, DisplayName: req.DisplayName, CreatedAt: s.now(),
	}
	creation, session, err := s.wa.BeginRegistration(user,
		webauthn.WithResidentKeyRequirement(protocol.ResidentKeyRequirementRequired),
	)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Stash both the WebAuthn session and the pending user under one transient
	// id so finish can resume with the same User.ID.
	tr, err := s.cfg.Store.NewTransient(*session, encodePendingUser(user), TransientTTL, s.now())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     TransientCookie,
		Value:    tr.ID,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(TransientTTL.Seconds()),
	})
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(creation)
}

func (s *Server) handleRegisterFinish(w http.ResponseWriter, r *http.Request) {
	tc, err := r.Cookie(TransientCookie)
	if err != nil {
		http.Error(w, "no in-flight registration", http.StatusBadRequest)
		return
	}
	tr, ok, err := s.cfg.Store.PopTransient(tc.Value, s.now())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !ok {
		http.Error(w, "registration expired or not found", http.StatusBadRequest)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: TransientCookie, Path: "/", MaxAge: -1})

	user, err := decodePendingUser(tr.Username)
	if err != nil {
		http.Error(w, "internal: bad transient", http.StatusInternalServerError)
		return
	}
	cred, err := s.wa.FinishRegistration(user, tr.Session, r)
	if err != nil {
		http.Error(w, "registration failed: "+err.Error(), http.StatusBadRequest)
		return
	}
	user.Credentials = append(user.Credentials, *cred)
	pending := &store.Pending{
		User:       *user,
		CreatedAt:  s.now(),
		RemoteAddr: r.RemoteAddr,
	}
	if err := s.cfg.Store.SavePending(pending); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "pending"})
}

func (s *Server) handleLoginBegin(w http.ResponseWriter, r *http.Request) {
	assertion, session, err := s.wa.BeginDiscoverableLogin()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	tr, err := s.cfg.Store.NewTransient(*session, "", TransientTTL, s.now())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     TransientCookie,
		Value:    tr.ID,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(TransientTTL.Seconds()),
	})
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(assertion)
}

func (s *Server) handleLoginFinish(w http.ResponseWriter, r *http.Request) {
	tc, err := r.Cookie(TransientCookie)
	if err != nil {
		http.Error(w, "no in-flight login", http.StatusBadRequest)
		return
	}
	tr, ok, err := s.cfg.Store.PopTransient(tc.Value, s.now())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !ok {
		http.Error(w, "login expired or not found", http.StatusBadRequest)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: TransientCookie, Path: "/", MaxAge: -1})

	var loggedIn *store.User
	handler := func(_, userHandle []byte) (webauthn.User, error) {
		u, err := s.cfg.Store.GetUserByHandle(userHandle)
		if err != nil {
			return nil, err
		}
		loggedIn = u
		return u, nil
	}
	cred, err := s.wa.FinishDiscoverableLogin(handler, tr.Session, r)
	if err != nil {
		http.Error(w, "login failed: "+err.Error(), http.StatusUnauthorized)
		return
	}
	if loggedIn == nil {
		http.Error(w, "login failed", http.StatusUnauthorized)
		return
	}
	// Replace the matching credential in-place so its sign-count is persisted.
	for i := range loggedIn.Credentials {
		if equalBytes(loggedIn.Credentials[i].ID, cred.ID) {
			loggedIn.Credentials[i] = *cred
			break
		}
	}
	if err := s.cfg.Store.SaveUser(loggedIn); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sess, err := s.cfg.Store.NewSession(loggedIn.Name, SessionTTL, s.now())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookie,
		Value:    sess.Token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(SessionTTL.Seconds()),
	})
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// encodePendingUser / decodePendingUser stash the in-flight registration user
// inside the Transient.Username field so finish can resume it. JSON keeps the
// User.ID round-trippable; the transient is short-lived and never seen by the
// browser, so the format is internal.
func encodePendingUser(u *store.User) string {
	b, _ := json.Marshal(u)
	return string(b)
}

func decodePendingUser(s string) (*store.User, error) {
	var u store.User
	if err := json.Unmarshal([]byte(s), &u); err != nil {
		return nil, err
	}
	return &u, nil
}

func equalBytes(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
