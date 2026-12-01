package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/guettli/agentloop/internal/alert"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/forgeauth"
	"github.com/guettli/agentloop/internal/forgetoken"
	"github.com/guettli/agentloop/internal/forgeusage"
	"github.com/guettli/agentloop/internal/metrics"
	"github.com/guettli/agentloop/internal/ratelimits"
	"github.com/guettli/agentloop/internal/webhook"
	"github.com/guettli/agentloop/internal/webui/apiv1"
	"github.com/guettli/agentloop/internal/webui/store"
	"github.com/guettli/otelhouseview/otelstore"
)

// SessionCookie is the cookie name carrying the authenticated session token.
const SessionCookie = "agentloop_session"

// TransientCookie is the cookie name carrying the in-flight WebAuthn ceremony
// id (registration or login).
const TransientCookie = "agentloop_webauthn"

// SessionTTL is the default authenticated-session lifetime.
const SessionTTL = 4 * 7 * 24 * time.Hour

// TransientTTL bounds how long a WebAuthn ceremony challenge stays valid.
const TransientTTL = 5 * time.Minute

// Config configures a Server.
type Config struct {
	// RPID is the Relying Party ID — the effective domain the UI is served
	// from (e.g. "agentloop.example.com" or "localhost"). Required.
	RPID string

	// RPDisplayName is shown by the platform's passkey UI.
	RPDisplayName string

	// WorkspaceIdleTimeout pauses a workspace without an open SSH tunnel
	// after this long (#1551); 0 never pauses.
	WorkspaceIdleTimeout time.Duration

	// SSHAliasPrefix overrides the prefix of ssh host aliases
	// (<prefix>--<repo>--<workspace>); empty derives it from the public
	// origin (sshprefix.go, #1546).
	SSHAliasPrefix string

	// ClientsDir holds the agentloop client binaries served at
	// /downloads/agentloop/<os>/<arch> (#1516 B4); empty means
	// defaultClientsDir, where the container image puts them.
	ClientsDir string

	// Origins is the set of allowed browser origins (e.g.
	// "https://agentloop.example.com", "http://localhost:8080"). Required.
	Origins []string

	// Data exposes repo/repo-data read helpers.
	Data *Data

	// Store persists users, sessions and transient ceremony data.
	Store *store.Store

	// OnWebhook is invoked when a verified, relevant forge webhook arrives
	// for the named loop. Nil disables webhook receipt: POST /webhooks/<loop>
	// then returns HTTP 503. The handler executes the callback synchronously
	// before responding 202, so the callback must not block (it is meant to
	// be a non-blocking "wake the tick loop" channel send).
	OnWebhook func(loopName string)

	// OnRepoPush is invoked for a verified push delivery on a loop that has
	// repo-triggered jobs enabled (issue #1224). It is deliberately separate
	// from OnWebhook: a push changes no issue's loop/* state, so the tick it
	// queues should run the repo-trigger scan and nothing else. nil (or a loop
	// without the feature) makes a push a 204, which is the pre-#1224
	// behaviour for every loop. Must not block.
	OnRepoPush func(loopName string)

	// OnWebhookVerified, if set, is invoked for every delivery whose signature
	// verifies — before the ping / not-relevant branches, because those prove
	// the hook is wired just as well as an actionable event does. The daemon
	// records it as the authoritative "webhook is wired" signal, which beats
	// the auto-install outcome the status would otherwise be derived from
	// (issue #964). nil drops the signal. Must not block.
	OnWebhookVerified func(loopName string)

	// OnIssueActivity, if set, is invoked after a Web UI action mutates an
	// issue (transition, urgent toggle, comment, abandon) with the loop name and
	// issue number. The daemon records it as a per-issue wake hint and queues a
	// prioritised tick so the just-touched issue is processed first instead of
	// waiting behind the queue (issue #448). nil disables the fast path —
	// actions still take effect on the next periodic tick. Must not block.
	OnIssueActivity func(loopName string, issue int)

	// MirrorApplyLabels, if set, is invoked with the freshly-written label set
	// after a Web UI action calls SetLabels on the forge (transition, urgent
	// toggle, abandon). The daemon writes it through to the loop's forgemirror
	// so the next read observes the change immediately, rather than waiting for
	// the hourly resync or a webhook delivery to update the mirror. Without
	// this, the SPA's post-action reload still reads the pre-change labels
	// (issue #897): the acting user's per-PAT forge client bypasses
	// tracker.CachedClient's own write-through. nil skips the write-through,
	// leaving the mirror to catch up on its usual cadence. Must not block.
	MirrorApplyLabels func(loopName string, number int, labels []string)

	// MirrorApplyIssueState, if set, is invoked after a Web UI action changes
	// the issue's forge state (open/closed) — currently only ReopenIssue
	// (issue #960). Same purpose as MirrorApplyLabels: keep the mirror in
	// step with the write so the SPA's post-action reload observes the
	// change without waiting for the periodic resync. nil skips the
	// write-through. Must not block.
	MirrorApplyIssueState func(loopName string, number int, state string)

	// OnIssueOpened, if set, is invoked when a verified webhook reports a
	// freshly-created issue (issues/opened on GitHub/Gitea, issue/open on
	// GitLab). The daemon records the issue number so the next tick's
	// wait-state sweep visits it first and writes the "received, queued"
	// acknowledgement at the top of the body (#591) — giving the reporter
	// immediate visible confirmation that AgentLoop received the issue,
	// before the slower label-state-machine pass classifies it. nil just
	// drops the visit-first hint — the issue still receives the wait-state
	// block once the per-tick sweep reaches it. Must not block.
	OnIssueOpened func(loopName string, issue int)

	// OnWebhookDirty, if set, is invoked with the verified event and raw body
	// just before OnWebhook, so the daemon can mark the affected forgemirror
	// resource(s) dirty. The handler does not decode the body itself — it hands
	// the verified envelope back out so webui stays free of forgemirror. Must
	// not block.
	OnWebhookDirty func(loopName string, ev webhook.Event, body []byte)

	// OnWebhookHint, if set, is invoked with the verified event and raw body
	// just before OnWebhook, so the daemon can extract the affected issue /
	// PR number and record a targeted hint for the next tick (issue #556).
	// The handler does not decode the body itself — it hands the verified
	// envelope back out. Must not block. nil disables targeted hints: the
	// tick still fires (OnWebhook), it just scans every loop's per-prompt
	// polls as a broad wake.
	OnWebhookHint func(loopName string, ev webhook.Event, body []byte)

	// DefaultWebhookSecret is the daemon-wide webhook secret used to verify a
	// delivery when a loop's config does not set its own webhookSecret. It is
	// the secret auto-installed hooks are registered with. Empty leaves loops
	// without their own secret unable to receive webhooks (HTTP 401).
	DefaultWebhookSecret string

	// OnAlert, when set, ingests an authenticated Prometheus Alertmanager
	// delivery for the named loop (issue #1166): it deduplicates the firing
	// group onto a single loop/sre issue — creating it via the traditional
	// summarizer when new — and wakes the loop. Nil disables the SRE alert
	// receiver: POST /alerts/<loop> then returns HTTP 503. Unlike OnWebhook this
	// runs synchronously and may block on forge calls (it mirrors RepoOnboarder),
	// so the handler responds 202 only after it returns. The per-loop opt-in is
	// Config.SREAlertsEnabled; the delivery is authenticated with the loop's
	// WebhookSecret (falling back to DefaultWebhookSecret).
	OnAlert func(ctx context.Context, loopName string, n *alert.Notification) error

	// Metrics is the shared in-memory metrics registry the daemon's tick
	// worker feeds. nil disables /metrics (the endpoint returns 503).
	Metrics *metrics.Registry

	// RateLimits is the daemon-wide in-memory tracker of active forge
	// rate-limit cooldowns (issue #511). The Web UI serves it via
	// GET /api/v1/rate-limits and emits SSE `rate-limits` events when the
	// snapshot changes. nil leaves the endpoint returning an empty list and
	// no SSE updates — equivalent to a healthy/never-throttled daemon.
	RateLimits *ratelimits.Tracker

	// ForgeAuth is the daemon-wide in-memory tracker of each loop's
	// forge-token health (issue #973). The Web UI serves it via
	// GET /api/v1/forge-auth so the SPA can render a "token unauthorized /
	// expiring soon" banner. nil leaves the endpoint reporting a healthy,
	// reachable token — the standalone `agentloop serve` posture.
	ForgeAuth *forgetoken.Tracker

	// OTelStore is the read-only backing store for the /ci/... HTML viewer.
	// Required (issue #646): agentloop depends on the otelhouse ClickHouse
	// infra with no fallback, so New returns an error if this is nil. OTLP
	// ingestion belongs to the multi-tenant otelhouse gateway, which writes
	// into the shared ClickHouse this store reads back from; the daemon never
	// accepts /v1/traces or /v1/logs itself.
	OTelStore otelstore.Store

	// ForgeUsage backs the forge API usage panel (issue #645): the
	// ClickHouse-backed ranking of forge API callers over a query window. It
	// is separate from OTelStore because it reads agentloop's own metrics out
	// of otel_metrics_sum rather than the shared trace/log read surface. nil
	// leaves GET /api/v1/forge-api/usage returning 503 so the SPA renders a
	// clean "not configured" state.
	ForgeUsage forgeusage.Store

	// TokenEncKey is the AES-256 key (raw 32 bytes) used to seal per-user
	// forge Personal Access Tokens at rest (issue #448). Nil disables the
	// forge-identity feature: PUT /api/v1/me/forge then returns 400 and the
	// action endpoints are unreachable (no identity can be connected). The
	// daemon decodes it from AGENTLOOP_TOKEN_ENC_KEY via
	// store.ParseEncryptionKey.
	TokenEncKey []byte

	// ForgeVerifier resolves a PAT to its forge login when a user connects an
	// identity. nil installs a default forgeauth.Verifier; tests inject a fake.
	ForgeVerifier ForgeVerifier

	// NewForgeClient builds a per-user forge client (a ForgeActor) from a repo
	// URL and the caller's decrypted PAT. nil installs a tracker.NewWithToken
	// wrapper; tests inject a fake so no network is touched.
	NewForgeClient ForgeClientFactory

	// ListForgeRepos lists the repositories owned by the caller's connected
	// forge login, for the Add-repo "Browse my repos" picker (issue #1095). nil
	// installs a tracker.ListReposForOwner wrapper; tests inject a fake so no
	// network is touched.
	ListForgeRepos ForgeRepoLister

	// SPA, when non-nil, is the built single-page app served from `/` and
	// `/assets/*` (issue #448). The daemon sets it from internal/webui/spa.FS
	// whenever a bundle is embedded; nil leaves `/` unrouted (404),
	// preserving the API-only surface for developer builds that skipped the
	// Vite step.
	SPA fs.FS

	// Docs, when non-nil, is the rendered documentation site served
	// unauthenticated under /docs (internal/docsite). It is read-only,
	// first-party content embedded in the binary, so it is public the same
	// way /api/v1/docs and /metrics are. nil leaves /docs unrouted (the SPA
	// catch-all does not own that prefix, so it simply 404s).
	Docs http.Handler

	// Explore, when non-nil, is otelhouseview's query workbench (an
	// explore.Service handler) mounted at /explore behind the same session auth
	// as the rest of the UI. It lets a tenant run read-only SQL against their
	// own telemetry in the shared otelhouse ClickHouse.
	//
	// The server strips the /explore prefix before handing the request over.
	// nil leaves /explore unrouted — the intended state on a build without a
	// ClickHouse to point it at.
	//
	// This handler authenticates NOTHING on its own; it is a read-only SQL
	// endpoint that expects its host to decide who may reach it. It is
	// registered only behind sessionGuard, and must never be registered
	// without it.
	Explore http.Handler

	// ConfigDB is the v2 config-in-DB store backing the /api/v1/repos edit
	// surface (issue #684). Writes go through the same *configdb.Store the
	// tick engine reads, so a persisted change is reflected on the next tick
	// without any reload dance. nil leaves the /api/v1/repos endpoints
	// returning HTTP 503 — the intended state on a `serve` process that was
	// not pointed at a --config-db and on any daemon still running the v1
	// file loader.
	ConfigDB *configdb.Store

	// RepoOnboarder, when non-nil, runs the "new repo" onboarding for a row
	// freshly persisted by POST /api/v1/repos (issue #686): install the forge
	// webhook via tracker.EnsureWebhook, ensure the loop/* labels exist, and
	// verify bot write access. A non-nil error rolls back the just-persisted
	// row so a failed attempt never leaves a half-configured repo in the
	// store — the "no silent partial setup" clause from the issue.
	// nil skips inline onboarding: the row is created and the daemon's next
	// tick runs the same (idempotent) setup on its own. Tests inject a stub.
	RepoOnboarder RepoOnboarder

	// RepoOffboarder, when non-nil, runs best-effort cleanup for a row about
	// to be removed by DELETE /api/v1/repos/{name} (issue #706): uninstall the
	// forge webhook so the forge stops delivering to /webhooks/{repo}. Errors
	// are logged and swallowed — a webhook-cleanup failure MUST NOT fail the
	// delete, or the operator ends up unable to decommission a repo whose
	// forge token has already been revoked. nil skips webhook uninstall: the
	// row is removed and a stale hook (if any) starts hitting 404 on the next
	// delivery. Tests inject a stub.
	RepoOffboarder RepoOffboarder
	// Workspaces creates, lists and deletes IDE workspaces (#1516 B1). nil
	// (no --workspace-templates) makes the workspace endpoints answer 503.
	Workspaces WorkspaceManager
}

// RepoOnboarder abstracts the daemon-side "new repo" onboarding sequence: install
// the forge webhook, ensure the loop/* labels exist, and verify the bot has
// write access. See Config.RepoOnboarder.
//
// userToken is the acting caller's forge PAT (already decrypted from
// store.ForgeIdentity) or "" when the caller has no forge identity connected.
// When set, the onboarder may use it to invite the bot as a collaborator on a
// repo the operator just added — the common footgun where the bot has never
// been granted push access to a freshly-created repo (issue #883). An empty
// token disables the invite step: the onboarder still runs, and a lacking
// bot-write-access surfaces the same actionable error it did before.
type RepoOnboarder func(ctx context.Context, repo *config.Repo, userToken string) error

// RepoOffboarder abstracts the daemon-side "remove repo" cleanup: uninstall the
// forge webhook. See Config.RepoOffboarder.
type RepoOffboarder func(ctx context.Context, repo *config.Repo) error

// Server is the Web UI HTTP handler. It serves the JSON API (auth, repos,
// runs), the forge webhook receiver, Prometheus /metrics, the /livez, /readyz
// and /healthz probes, the /ci/... CI trace viewer, the embedded /docs site and
// the SPA (issue #254 replaced the server-rendered HTML removed in #255).
type Server struct {
	cfg        Config
	wa         *webauthn.WebAuthn
	mux        *http.ServeMux
	now        func() time.Time
	broker     *Broker
	claudeAuth *claudeAuth
	geminiAuth *geminiAuth

	// takeoverMu serialises developer takeovers and handbacks (#1516 B3).
	takeoverMu sync.Mutex

	// cliLogins holds the device logins of `agentloop login` (#1516 B4).
	cliLogins *cliLogins

	// wsActivity counts open SSH tunnels for the idle timer (#1551).
	wsActivity *workspaceActivity

	// workspaceGitTransport, when set, carries the workspace git proxy's
	// upstream requests (tests point it at a TLS test server).
	workspaceGitTransport http.RoundTripper

	// pollerMu guards poller against concurrent read/write between the
	// goroutine that owns RunEventPoller and request handlers that read the
	// cached dashboard snapshot off it (issue #908).
	pollerMu sync.Mutex
	poller   *Poller
}

// New constructs a Server.
func New(cfg Config) (*Server, error) {
	if cfg.SSHAliasPrefix != "" {
		if err := validSSHAliasPrefix(cfg.SSHAliasPrefix); err != nil {
			return nil, fmt.Errorf("--ssh-alias-prefix: %w", err)
		}
	}
	if cfg.RPID == "" {
		return nil, fmt.Errorf("passkey-domain is required")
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
	if cfg.ForgeVerifier == nil {
		cfg.ForgeVerifier = &forgeauth.Verifier{}
	}
	if cfg.NewForgeClient == nil {
		cfg.NewForgeClient = defaultForgeClientFactory
	}
	if cfg.ListForgeRepos == nil {
		cfg.ListForgeRepos = defaultForgeRepoLister
	}
	s := &Server{cfg: cfg, wa: wa, mux: http.NewServeMux(), now: time.Now, broker: NewBroker(), claudeAuth: newClaudeAuth(), geminiAuth: newGeminiAuth(), cliLogins: newCLILogins(), wsActivity: newWorkspaceActivity(time.Now())}
	s.routes()
	return s, nil
}

// Broker returns the SSE event broker. Callers (the daemon, tests) use it to
// publish events or to start a Poller that emits change events on a tick.
func (s *Server) Broker() *Broker { return s.broker }

// newPoller builds the interval-tick fallback Poller wired to this server's
// Data, broker and clock. Shared by WarmDashboard (which runs one synchronous
// dashboard tick before the listener accepts traffic) and RunEventPoller
// (which drives it on an interval) so both paths produce an identically-wired
// Poller.
func (s *Server) newPoller() *Poller {
	p := &Poller{
		Data:    s.cfg.Data,
		Broker:  s.broker,
		Now:     s.now,
		Metrics: s.cfg.Metrics,
	}
	if s.cfg.RateLimits != nil {
		p.RateLimits = rateLimitsAdapter{tracker: s.cfg.RateLimits, mapper: s.rateLimitsView}
	}
	return p
}

// WarmDashboard installs the event Poller (unless one is already running) and
// runs a single synchronous dashboard tick so LatestDashboard is populated
// before the HTTP listener starts accepting requests. Without this, the
// listener and the poller start in unordered goroutines, so the first
// /api/v1/dashboard request lands in the cold window before any tick has
// fired and pays a full live directory scan (issue #1017). Calling it once at
// startup closes that window; RunEventPoller reuses the installed Poller so
// the warm snapshot is not discarded.
//
// MUST be called before Run is live. It ticks the Poller on the caller's
// goroutine, while Run's gate state (snapshotsStale, coalescing) is owned by
// Run's goroutine without a lock. serve.go satisfies this today by calling
// WarmDashboard strictly before `go RunEventPoller`; calling it afterwards
// would be a data race (issue #1452).
func (s *Server) WarmDashboard() {
	s.pollerMu.Lock()
	if s.poller == nil {
		s.poller = s.newPoller()
	}
	p := s.poller
	s.pollerMu.Unlock()
	// tickDashboard does its own disk scan outside pollerMu/dashboardMu, so
	// this blocks only the caller (startup), never a request handler.
	p.tickDashboard(s.now())
}

// RunEventPoller starts the interval-tick fallback Poller and blocks until
// ctx is cancelled. The daemon calls this in a goroutine so the SSE stream
// has change events to emit without requiring per-state hooks in the data
// layer (the "first cut" described in #259). It reuses the Poller installed
// by a prior WarmDashboard call so the warmed dashboard snapshot survives the
// hand-off, constructing a fresh one only when startup skipped warming.
func (s *Server) RunEventPoller(ctx context.Context) {
	// Expose the Poller so GetDashboard can short-circuit to its cached
	// JSON snapshot instead of re-walking every loop's issues on every
	// page open (issue #908).
	s.pollerMu.Lock()
	p := s.poller
	if p == nil {
		p = s.newPoller()
		s.poller = p
	}
	s.pollerMu.Unlock()
	p.Run(ctx)
	s.pollerMu.Lock()
	if s.poller == p {
		s.poller = nil
	}
	s.pollerMu.Unlock()
}

// latestDashboardJSON returns the JSON bytes of the most recently published
// DashboardView, or nil when no Poller is running, no tick has fired, or the
// snapshot is older than maxDashboardAge. The HTTP handler for
// GET /api/v1/dashboard uses this to serve first paint from cache rather than
// recomputing the full dashboard on every request; nil sends it down the live
// path instead.
//
// Also records the request, which is what keeps the snapshot warm while no SSE
// subscriber is connected (issue #1469). Both halves belong here because this
// is the one place a dashboard read passes through.
func (s *Server) latestDashboardJSON() []byte {
	s.pollerMu.Lock()
	p := s.poller
	s.pollerMu.Unlock()
	if p == nil {
		return nil
	}
	now := s.now()
	p.NoteDashboardRequest(now)
	return p.LatestDashboardFresh(now, maxDashboardAge)
}

// rateLimitsAdapter bridges *ratelimits.Tracker into the Poller's
// RateLimitsSnapshotter interface, going through the same View helper that
// serves GET /api/v1/rate-limits so both surfaces stay in sync.
type rateLimitsAdapter struct {
	tracker *ratelimits.Tracker
	mapper  func(now time.Time) apiv1.RateLimitsView
}

func (a rateLimitsAdapter) View(now time.Time) apiv1.RateLimitsView {
	return a.mapper(now)
}

// rateLimitsView renders the daemon's rate-limit snapshot in the same shape
// the API exposes. Lives on Server (not apiHandler) so the Poller can call
// it without owning an apiHandler instance.
func (s *Server) rateLimitsView(now time.Time) apiv1.RateLimitsView {
	if s.cfg.RateLimits == nil {
		return apiv1.RateLimitsView{Active: []apiv1.RateLimitEntry{}}
	}
	entries := s.cfg.RateLimits.Active(now)
	out := apiv1.RateLimitsView{Active: make([]apiv1.RateLimitEntry, 0, len(entries))}
	for _, st := range entries {
		out.Active = append(out.Active, apiv1.RateLimitEntry{
			Loop:         st.Loop,
			Repo:         st.Repo,
			Kind:         apiv1.RateLimitEntryKind(st.Kind),
			LimitedUntil: st.LimitedUntil,
			ObservedAt:   st.ObservedAt,
		})
	}
	return out
}

// SetClock overrides time.Now for tests.
func (s *Server) SetClock(now func() time.Time) {
	s.now = now
	if s.claudeAuth != nil {
		s.claudeAuth.now = now
	}
	if s.geminiAuth != nil {
		s.geminiAuth.now = now
	}
}

func (s *Server) routes() {
	s.mux.HandleFunc("POST /logout", s.handleLogout)

	s.mux.HandleFunc("POST /auth/register/begin", s.handleRegisterBegin)
	s.mux.HandleFunc("POST /auth/register/finish", s.handleRegisterFinish)
	s.mux.HandleFunc("POST /auth/login/begin", s.handleLoginBegin)
	s.mux.HandleFunc("POST /auth/login/finish", s.handleLoginFinish)

	s.mux.HandleFunc("POST /webhooks/{loop}", s.handleWebhook)

	// POST /alerts/{loop} is the SRE alert receiver (issue #1166), public like
	// /webhooks the same way: it authenticates itself via the loop's shared
	// secret rather than a session cookie.
	s.mux.HandleFunc("POST /alerts/{loop}", s.handleAlert)

	// The workspace git proxy (#1516 B3) authenticates itself with the
	// short-lived per-repo token a workspace's clone-repo carries.
	s.mux.HandleFunc(workspaceGitPrefix+"{repo}/{op...}", s.handleWorkspaceGit)

	// /metrics is intentionally unauthenticated: Prometheus scrapers do not
	// carry session cookies. The operator binds the listener to localhost or
	// fronts it with a TLS/auth proxy (same pattern as the rest of the Web UI).
	s.mux.HandleFunc("GET /metrics", s.handleMetrics)

	// Probes, unauthenticated for the same reason as /metrics: the kubelet does
	// not carry a session cookie. They leak nothing — "ok" or a store error.
	// See health.go for why liveness and readiness check different things.
	s.mux.HandleFunc("GET /livez", s.handleLivez)
	s.mux.HandleFunc("GET /readyz", s.handleReadyz)
	s.mux.HandleFunc("GET /healthz", s.handleLivez)

	// CI viewer. When cfg.OTelStore is nil, the routes return 503 Service
	// Unavailable. Producers (agentloop itself, Dagger) export OTLP
	// to the multi-tenant otelhouse gateway, which lands the data in the
	// shared ClickHouse; the daemon queries those tables read-only.
	//
	// Session-guarded (issue #1066): the index lists private-repo CI runs with
	// ci.repo, ci.branch, ci.commit and pipeline span names, and the per-trace
	// page renders the log records emitted under each span. That is not
	// world-readable data, so /ci/... sits behind the same sessionGuard as
	// /explore rather than trusting a fronting auth proxy the way /metrics does.
	// The link the CI workflow posts into each run summary still resolves for a
	// logged-in reader; a logged-out browser is redirected to the login page.
	s.mux.Handle("GET /ci/", s.sessionGuard(http.HandlerFunc(s.handleCIIndex)))
	s.mux.Handle("GET /ci/{traceID}", s.sessionGuard(http.HandlerFunc(s.handleCITrace)))

	// /api/v1/summary is the unauthenticated operator view consumed by the
	// `agentloop cluster-status` CLI via the API server's pod-proxy subresource
	// (see internal/k8s.PodProxyGet). It is read-only and unauthenticated at
	// this layer for the same reason /metrics is: any caller already needed
	// namespace-level RBAC to reach the Pod through the proxy. Registered
	// before mountAPIv1 so the more-specific pattern takes precedence; the
	// codegen surface mounts a disjoint set of operations and never owns this
	// path.
	s.mux.HandleFunc("GET /api/v1/summary", s.handleSummary)

	// Published spec + interactive docs. Unauthenticated — the spec is the
	// public-facing contract and is read-only; the docs viewer is a static
	// HTML stub that loads the spec from the same origin. See docs/api.md for
	// the versioning + stability policy.
	s.mux.HandleFunc("GET /api/v1/openapi.yaml", s.handleOpenAPIYAML)
	s.mux.HandleFunc("GET /api/v1/openapi.json", s.handleOpenAPIJSON)
	s.mux.HandleFunc("GET /api/v1/docs", s.handleAPIDocs)

	// Claude subscription reconnect (issue: self-service re-auth). Hand-written
	// rather than codegen'd because it drives a stateful `claude setup-token`
	// pty session that does not fit the CRUD spec surface. Authenticated
	// per-handler (operator only). Registered before mountAPIv1 so these exact
	// paths are owned here and never collide with the generated surface.
	// Device login for `agentloop login` (#1516 B4, clilogin.go). start and
	// poll are unauthenticated (the device code is the poller's secret);
	// lookup and decide take a browser session only.
	s.mux.HandleFunc("GET /api/v1/server-info", s.handleServerInfo)
	s.mux.HandleFunc("POST /api/v1/cli-login/start", s.handleCLILoginStart)
	s.mux.HandleFunc("POST /api/v1/cli-login/poll", s.handleCLILoginPoll)
	s.mux.HandleFunc("POST /api/v1/cli-login/lookup", s.handleCLILoginLookup)
	s.mux.HandleFunc("POST /api/v1/cli-login/decide", s.handleCLILoginDecide)

	// The small agentloop client for developer machines (#1516 B4,
	// downloads.go). Unauthenticated: the binaries are in the public image.
	s.mux.HandleFunc("GET /downloads/agentloop/{os}/{arch}", s.handleClientDownload)

	s.mux.HandleFunc("GET /api/v1/claude-auth", s.handleClaudeAuthStatus)
	s.mux.HandleFunc("POST /api/v1/claude-auth/start", s.handleClaudeAuthStart)
	s.mux.HandleFunc("POST /api/v1/claude-auth/code", s.handleClaudeAuthCode)

	// Long-lived setup-token auth (issue #1352), EXPERIMENTAL: every one of these
	// 404s unless the daemon opts in via AGENTLOOP_CLAUDE_SETUP_TOKEN=experimental.
	// They all route through setupTokenEntryAllowed so the gate and the auth check
	// cannot drift apart between them. The first two are the paste path
	// (claudesetuptoken.go); start and code drive `claude setup-token` under a
	// pty to mint one (claudesetuptokenmint.go); the two captures routes read
	// back what a failed mint kept (claudesetuptokencaptures.go) -- they can
	// return a credential, which is their purpose.
	s.mux.HandleFunc("POST /api/v1/claude-auth/setup-token", s.handleClaudeSetupToken)
	s.mux.HandleFunc("DELETE /api/v1/claude-auth/setup-token", s.handleClaudeSetupToken)
	s.mux.HandleFunc("POST /api/v1/claude-auth/setup-token/start", s.handleClaudeSetupTokenMintStart)
	s.mux.HandleFunc("POST /api/v1/claude-auth/setup-token/code", s.handleClaudeSetupTokenMintCode)
	s.mux.HandleFunc("GET /api/v1/claude-auth/setup-token/captures", s.handleClaudeSetupTokenCaptures)
	s.mux.HandleFunc("GET /api/v1/claude-auth/setup-token/captures/{name}", s.handleClaudeSetupTokenCapture)

	// Gemini reconnect: hand-registered exact paths (not codegen'd), mirroring
	// claude-auth. Gemini has no scriptable OAuth, so this manages the API key
	// the CLI reads from ~/.gemini/.env (see geminiauth.go). Operator-only.
	s.mux.HandleFunc("GET /api/v1/gemini-auth", s.handleGeminiAuthStatus)
	s.mux.HandleFunc("POST /api/v1/gemini-auth/key", s.handleGeminiAuthKey)
	s.mux.HandleFunc("POST /api/v1/gemini-auth/disconnect", s.handleGeminiAuthDisconnect)

	// Anthropic-quota banner (issue #909). Hand-written for the same reason
	// as /api/v1/claude-auth: it reports a daemon-wide state (loops parked
	// in a rate-limit cooldown) that has no CRUD shape to codegen from.
	// Authenticated per-handler (operator only). Registered before
	// mountAPIv1 so this exact path is owned here.
	s.mux.HandleFunc("GET /api/v1/agent-quota", s.handleAgentQuotaStatus)

	// Parked-review-lane banner. Hand-written for the same reason as
	// /api/v1/agent-quota: a daemon-wide state (loops whose reviewing agent
	// cannot start) with no CRUD shape to codegen from. A parked lane escalates
	// nothing, so this endpoint is the UI's only window onto it.
	s.mux.HandleFunc("GET /api/v1/review-holds", s.handleReviewHoldStatus)

	// Forge-token health banner (issue #973). Hand-written for the same reason
	// as /api/v1/claude-auth and /api/v1/agent-quota: it reports a daemon-wide
	// state (loops 401ing on the shared forge token, or that token nearing
	// expiry) that has no CRUD shape to codegen from. Authenticated
	// per-handler (operator only). Registered before mountAPIv1 so this exact
	// path is owned here.
	s.mux.HandleFunc("GET /api/v1/forge-auth", s.handleForgeAuthStatus)

	// Attachment upload (issue #1318). Hand-written and registered before
	// mountAPIv1 for the same reason as /api/v1/claude-auth: it is the only
	// multipart endpoint, and the generated JSON pipeline does not model file
	// bodies. Authenticated per-handler, mirroring CreateLoopIssue's forge
	// identity + usernames-allowlist gate. Registered as an exact path so it
	// never collides with the generated /api/v1/loops/{loop}/... surface.
	s.mux.HandleFunc("POST /api/v1/loops/{loop}/attachments", s.handleUploadAttachment)

	// /api/v1/* — the generated handler surface backed by Data and Store.
	s.mountAPIv1()

	// Public attachment serving (issue #1318). Unauthenticated by design: the
	// SHA-256 in the path is the unguessable capability token, and both the
	// forge (rendering markdown via camo) and the worker pod fetch it without a
	// session cookie. handleServeAttachment hardens it — nosniff always, inline
	// only for a raster-image allowlist, forced download for everything else.
	// Registered before the SPA catch-all so the /attachments prefix is owned
	// here.
	s.mux.HandleFunc("GET /attachments/{hash}/{name}", s.handleServeAttachment)

	// Public documentation site. Unauthenticated and read-only — the docs are
	// first-party content embedded in the binary, same posture as /api/v1/docs
	// and /metrics. Registered before the SPA catch-all so the /docs prefix is
	// owned here; the trailing-slash subtree pattern serves every page, and the
	// bare /docs redirects into it.
	if s.cfg.Docs != nil {
		s.mux.Handle("GET /docs/", http.StripPrefix("/docs/", s.cfg.Docs))
		s.mux.HandleFunc("GET /docs", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/docs/", http.StatusMovedPermanently)
		})
	}

	// The otelhouseview query workbench. Registered without a method pattern:
	// unlike /docs it is not read-only navigation — the SPA POSTs SQL to its
	// own /api routes underneath this prefix.
	//
	// sessionGuard is not optional. The handler underneath runs arbitrary
	// read-only SQL and authenticates nothing itself, so the guard is what
	// stands between it and the internet. Do not register cfg.Explore without
	// it, and do not add a "just for local testing" bypass.
	if s.cfg.Explore != nil {
		s.mux.Handle(ExplorePrefix+"/", s.sessionGuard(
			withContextTimeout(exploreQueryTimeout,
				http.StripPrefix(ExplorePrefix, s.cfg.Explore))))
		s.mux.HandleFunc("GET "+ExplorePrefix, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, ExplorePrefix+"/", http.StatusMovedPermanently)
		})
	}

	// Static SPA, mounted whenever a bundle is embedded. Registered last and
	// with exact-root / subtree patterns so it never shadows the API,
	// /auth, /metrics or /webhooks routes above. The app uses History API
	// routing (issue #510), so every navigable URL is an actual server path:
	// `/` (index), `/assets/*` (bundle), and the SPA-owned prefixes
	// `/loops/...` and `/issues/...` which fall through to handleSPAIndex so
	// deep links and refreshes boot the SPA at the correct view. Adding a new
	// top-level SPA route means registering it here.
	if s.cfg.SPA != nil {
		fileServer := http.FileServerFS(s.cfg.SPA)
		s.mux.HandleFunc("GET /{$}", s.handleSPAIndex)
		s.mux.Handle("GET /assets/", fileServer)
		s.mux.HandleFunc("GET /forge-api", s.handleSPAIndex)
		s.mux.HandleFunc("GET /reconnect", s.handleSPAIndex)
		s.mux.HandleFunc("GET /loops/{loop}", s.handleSPAIndex)
		s.mux.HandleFunc("GET /loops/{loop}/new", s.handleSPAIndex)
		s.mux.HandleFunc("GET /loops/{loop}/tokens", s.handleSPAIndex)
		s.mux.HandleFunc("GET /loops/{loop}/health", s.handleSPAIndex)
		s.mux.HandleFunc("GET /stats/runs", s.handleSPAIndex)
		s.mux.HandleFunc("GET /changelog", s.handleSPAIndex)
		s.mux.HandleFunc("GET /cli-login", s.handleSPAIndex)
		s.mux.HandleFunc("GET /repos", s.handleSPAIndex)
		s.mux.HandleFunc("GET /repos/{name}", s.handleSPAIndex)
		s.mux.HandleFunc("GET /repos/{name}/chat", s.handleSPAIndex)
		s.mux.HandleFunc("GET /repos/{name}/chat/{chatId}", s.handleSPAIndex)
		s.mux.HandleFunc("GET /issues/{loop}/{number}", s.handleSPAIndex)
		s.mux.HandleFunc("GET /issues/{loop}/{number}/plan-diff", s.handleSPAIndex)
		s.mux.HandleFunc("GET /issues/{loop}/{number}/pr-diff", s.handleSPAIndex)
		s.mux.HandleFunc("GET /issues/{loop}/{number}/chat", s.handleSPAIndex)
		s.mux.HandleFunc("GET /issues/{loop}/{number}/runs/{run}", s.handleSPAIndex)
		s.mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "not found", http.StatusNotFound)
		})
	}
}

// handleSPAIndex serves the SPA entrypoint at `/`. index.html is served with no
// cache (it references content-hashed assets that ARE cacheable), so a redeploy
// is picked up on the next load.
func (s *Server) handleSPAIndex(w http.ResponseWriter, r *http.Request) {
	b, err := fs.ReadFile(s.cfg.SPA, "index.html")
	if err != nil {
		http.Error(w, "SPA index not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(b)
	_ = r
}

// handleMetrics serves the Prometheus text-format exposition of the same
// OpenTelemetry meters the process pushes over OTLP (internal/metrics feeds one
// MeterProvider into both readers). Returns 503 when the caller wired no
// registry into the Config — an embedding without metrics, not a deployment
// state the daemon ever reaches.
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

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(SessionCookie); err == nil {
		_ = s.cfg.Store.DeleteSession(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: SessionCookie, Path: "/", MaxAge: -1})
	w.WriteHeader(http.StatusNoContent)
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
	setTransientCookie(w, tr.ID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(creation)
}

// setTransientCookie writes the in-flight WebAuthn ceremony cookie. Both
// begin handlers (register and login) call this so the cookie attributes
// stay in lockstep.
func setTransientCookie(w http.ResponseWriter, id string) {
	http.SetCookie(w, &http.Cookie{
		Name:     TransientCookie,
		Value:    id,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(TransientTTL.Seconds()),
	})
}

// clearTransientCookie expires the in-flight WebAuthn ceremony cookie. Both
// finish handlers call this once the transient has been consumed (or has
// expired) so the browser stops sending the stale id on later requests.
func clearTransientCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: TransientCookie, Path: "/", MaxAge: -1})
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
	clearTransientCookie(w)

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
	setTransientCookie(w, tr.ID)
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
	clearTransientCookie(w)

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
		if bytes.Equal(loggedIn.Credentials[i].ID, cred.ID) {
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
