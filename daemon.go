package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/buildinfo"
	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/forgetoken"
	"github.com/guettli/agentloop/internal/forgeusage"
	"github.com/guettli/agentloop/internal/installhist"
	"github.com/guettli/agentloop/internal/k8s"
	"github.com/guettli/agentloop/internal/metrics"
	"github.com/guettli/agentloop/internal/modelproxy"
	"github.com/guettli/agentloop/internal/ratelimits"
	"github.com/guettli/agentloop/internal/runstore"
	"github.com/guettli/agentloop/internal/webhook"
	"github.com/guettli/agentloop/internal/webui"
	"github.com/guettli/agentloop/internal/webui/store"
	"github.com/guettli/otelhouseview/explore"
	"github.com/guettli/otelhouseview/otelstore"
)

// newDaemonCmd implements: agentloop daemon [flags]
//
// daemon runs both the read-only Web UI server and the periodic agent loop
// ticks in a single Go process. It is Kubernetes-only: each tick dispatches
// per-issue agents as batch/v1.Jobs via internal/k8s.JobDispatcher.
func newDaemonCmd() *cobra.Command {
	var (
		dataDir        string
		configDB       string
		addr           string
		rpID, rpName   string
		origins        string
		interval       time.Duration
		jobTemplate    string
		workerBinary   string
		webhookBaseURL string
		runstoreAddr   string
		debugAddr      string
		workspaces     bool
		wsOwner        string
		wsStorage      k8s.WorkspaceStorage
		wsIdle         time.Duration
		sshAliasPrefix string
		prebuild       bool
		cacheRepo      string
		cacheSecret    string
		modelProxy     modelProxyFlags
	)
	cmd := &cobra.Command{
		Use:           "daemon",
		Short:         "Run both the Web UI server and the periodic agent loop",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			logStartupBuildInfo()
			if err := wsStorage.Validate(); err != nil {
				return fmt.Errorf("daemon: %w", err)
			}
			if workspaces && wsOwner == "" {
				return fmt.Errorf("daemon: --workspace-templates needs --workspace-owner-deployment (env AGENTLOOP_WORKSPACE_OWNER_DEPLOYMENT), the daemon's own Deployment, which owns the templates")
			}
			if err := validatePrebuildCacheRepo(prebuild, cacheRepo); err != nil {
				return fmt.Errorf("daemon: %w", err)
			}
			if err := modelProxy.validate(); err != nil {
				return fmt.Errorf("daemon: %w", err)
			}
			if err := startDebugServer(cmd.Context(), debugAddr); err != nil {
				return fmt.Errorf("daemon: %w", err)
			}
			if err := k8s.RequireInCluster(); err != nil {
				return fmt.Errorf("daemon: %w", err)
			}
			dbPath, err := resolveConfigDBPath(configDB)
			if err != nil {
				return err
			}
			if err := refuseLegacyRepoTree(dbPath); err != nil {
				return err
			}
			resolvedData, err := resolveDataDir(dataDir)
			if err != nil {
				return err
			}
			recordInstallHistory(resolvedData)

			// Run database (agentloop#1516 C2): with AGENTLOOP_PG_DSN set,
			// every RunStore write is also copied to Postgres, and run files
			// missing from the volume are restored from there before anything
			// reads them. Without it the run files live on the volume only.
			runStore, closeRunDB, err := openRunDB(cmd.Context(), os.Getenv(runDBDSNEnv), resolvedData)
			if err != nil {
				return err
			}
			defer closeRunDB()
			agent.SetStore(runStore)

			// RunStore gRPC server: PV-free workers dial the leader, which hosts
			// the RunStore and writes their bytes to its own PVC (issue #1089).
			// The server is started further down, once the tick wake machinery
			// (hints + queueTick) exists: its output-close callback wakes the
			// owning loop to finalize a finished chat run promptly (issue #1295).
			// Bind the listener here so a port clash still fails fast, before the
			// rest of daemon setup.
			runstoreListener, err := net.Listen("tcp", runstoreAddr)
			if err != nil {
				return fmt.Errorf("daemon: runstore listen %s: %w", runstoreAddr, err)
			}

			originList := splitOrigins(origins)
			if len(originList) == 0 {
				originList = []string{"http://" + addr}
			}

			// Webhook auto-install + verification share one daemon-wide secret
			// (agentloop-secrets -> AGENTLOOP_WEBHOOK_SECRET). The public base
			// URL defaults to the first configured origin.
			webhookSecret := os.Getenv("AGENTLOOP_WEBHOOK_SECRET")
			if webhookBaseURL == "" && len(originList) > 0 {
				webhookBaseURL = originList[0]
			}

			// Tick channel: capacity 1 + non-blocking sends collapse a burst
			// of webhooks (or a ticker collision with an in-flight tick) into
			// at most one queued follow-up tick.
			tickChan := make(chan struct{}, 1)
			// periodicDue is set by the ticker and cleared by the tick worker.
			// It is deliberately NOT the channel token: the token is shared
			// with queueTick and gets collapsed, so the worker cannot tell a
			// safety-net tick from a webhook one. Without this flag, a webhook
			// hint recorded while a tick was in flight would narrow the
			// safety-net tick that runs next -- and a push hint would narrow it
			// all the way down to one loop's repo-trigger scan (issue #1224).
			var periodicDue atomic.Bool
			queueTick := func() {
				select {
				case tickChan <- struct{}{}:
				default:
					// A tick is already queued; the in-flight one will
					// reconcile any state this webhook / action reports.
				}
			}
			// Per-loop wake hints. A UI action (issue #448) records the affected
			// (loop, issue) so the next tick prioritises it. A webhook delivery
			// (issue #556) records the affected (loop, issue|PR) AND marks the
			// loop as the only one the scheduler should touch on this tick — so
			// a single comment on one repo no longer triggers a full pass over
			// every configured loop.
			hints := newTickHints()
			wake := func(loopName string) {
				slog.Info("webhook received; queueing tick", "component", "daemon", "loop", loopName)
				hints.markLoopOnly(loopName)
				queueTick()
			}
			// A push wake (issue #1224) is deliberately narrower than `wake`:
			// it queues a tick that runs only the loop's repo-triggered-job
			// scan. A push changes no issue's loop/* state, so running the
			// full pass on every push would hand back the forge-quota saving
			// issue #616 made — which is why push is opt-in per loop in the
			// first place.
			wakeRepoTrigger := newRepoPushWake(hints, queueTick)
			wakeIssue := func(loopName string, issue int) {
				slog.Info("UI action; queueing prioritised tick", "component", "daemon", "loop", loopName, "issue", issue)
				hints.add(loopName, issue)
				queueTick()
			}

			// Per-issue "fresh opened" ack hints (#539): the webhook layer
			// reports issues/opened deliveries here so the next tick can
			// prepend the agentloop:seen block on the body, giving the
			// reporter an immediate "received" acknowledgement. Kept
			// separate from priority hints because the semantics differ —
			// a UI comment on an existing issue is a priority hint but not
			// a fresh-opened ack, and a fresh-opened ack should fire even
			// when the issue carries no input label yet (which would never
			// reach the prioritised input-queue path).
			openedHints := newTickHints()
			ackOpened := func(loopName string, issue int) {
				slog.Info("webhook reports issue opened; queueing ack", "component", "daemon", "loop", loopName, "issue", issue)
				openedHints.add(loopName, issue)
				hints.add(loopName, issue)
				queueTick()
			}

			// One registry per process is shared between the tick worker and
			// the Web UI handler, so /metrics and the dashboard health card
			// observe the same numbers. Created before the model proxy, which
			// meters usage into it.
			reg := metrics.NewRegistry()
			// Detached from cmd.Context(): that context is already cancelled by
			// the time this defer runs on SIGTERM, and the OTLP push exporter
			// has a batch worth keeping at exactly that moment.
			defer func() { _ = reg.Shutdown(context.WithoutCancel(cmd.Context())) }()

			// Start the runstore gRPC server now that the wake machinery exists.
			// Its output-close callback fires when a PV-free worker finishes
			// writing output.json; for a repo-chat run (a synthetic key at or
			// above ReservedChatKeyBase) it wakes the owning loop with a
			// finalize-only hint so the reply is appended within seconds instead
			// of on the next periodic tick (issue #1295). The callback runs on
			// the gRPC handler goroutine, so it only records a hint and does a
			// non-blocking tick enqueue — never blocking the worker's RPC.
			// Per-repo GitHub App tokens for workers (issue #1623), served over
			// the RunStore. nil when no App is configured or no RunStore runs;
			// workers then keep their own forge token.
			var forgeTokens *forgeTokenSource
			if runstoreListener != nil {
				forgeTokens, err = newForgeTokenSourceFromEnv()
				if err != nil {
					return fmt.Errorf("daemon: GitHub App: %w", err)
				}
				credentialHome := os.Getenv("HOME")
				onOutputClosed := func(ref runstore.RunRef) {
					if ref.Issue < runstore.ReservedChatKeyBase {
						return // a per-issue run; its lane is reaped on the tick as before
					}
					slog.Info("chat run output closed; queueing finalize tick",
						"component", "daemon", "loop", ref.Loop)
					hints.markChatFinalize(ref.Loop)
					queueTick()
				}
				// Every RunStore caller is a worker Pod with a pod-bound token
				// limited to its own run (#1540). The shared RUNSTORE_TOKEN is
				// gone; say so if the deployment still sets it.
				if os.Getenv("RUNSTORE_TOKEN") != "" {
					slog.Warn("RUNSTORE_TOKEN is set but no longer used: the RunStore accepts only Pod-bound worker tokens (#1540); remove it from the deployment",
						"component", "daemon")
				}
				podAuthClient, err := k8s.NewInClusterClient()
				if err != nil {
					return fmt.Errorf("daemon: runstore token review client: %w", err)
				}
				podAuth := func(ctx context.Context, token string) (runstore.PodCaller, error) {
					run, err := podAuthClient.ReviewWorkerToken(ctx, token)
					if err != nil {
						return runstore.PodCaller{}, err
					}
					return runstore.PodCaller{Pod: run.Pod, Loop: run.Loop, Issue: run.Issue,
						RunTS: run.RunTS, Session: run.Session, RepoURL: run.RepoURL}, nil
				}
				if modelProxy.enabled() {
					if err := startModelProxy(modelProxy, podAuth, modelUsageSink(resolvedData, runStore, reg)); err != nil {
						return fmt.Errorf("daemon: %w", err)
					}
				}
				serveOpts := []runstore.ServerOption{
					runstore.WithCredentialRPCs(!modelProxy.forAllWorkers()),
					runstore.WithStore(runStore),
					runstore.WithOutputClosed(onOutputClosed),
					runstore.WithPodAuthenticator(podAuth),
				}
				if forgeTokens != nil {
					serveOpts = append(serveOpts, runstore.WithForgeTokens(forgeTokens.token))
					slog.Info("runstore serves per-repo GitHub App tokens to workers")
				}
				go func() {
					if serveErr := runstore.Serve(runstoreListener, resolvedData, credentialHome, serveOpts...); serveErr != nil {
						slog.Error("runstore gRPC server stopped", "err", serveErr)
					}
				}()
				slog.Info("runstore gRPC server listening", "addr", runstoreAddr, "base", resolvedData, "credential_home", credentialHome)
			}

			// One rate-limit tracker per process, shared the same way so
			// every loop reports into it and the Web UI banner + per-loop
			// detail observe a single coherent snapshot (issue #511).
			rateLimits := ratelimits.New()

			// One forge-token health tracker per process, shared the same way
			// so a 401/expiry outage on the shared token surfaces once in the
			// Web UI banner + operator alert instead of a silent 401 per loop
			// per tick (issue #973).
			forgeAuth := forgetoken.New()

			ctx := cmd.Context()

			// CI viewer backend. The daemon accepts no OTLP itself: it
			// *pushes* its spans, meters and logs to the multi-tenant
			// otelhouse gateway, which stamps the tenant from the verified
			// JWT and writes them into otelhouse's shared ClickHouse with the
			// stock clickhouseexporter. CLICKHOUSE_DSN reads them back as the
			// agentloop_ro user. Which rows that user sees is decided in
			// ClickHouse (row policies on ResourceAttributes['tenant'], or no
			// row policy at all; see openExplore). ClickHouse is a soft dependency (issue #1036):
			// if unreachable or unset at startup, the daemon logs a warning
			// and starts with OTel / query workbench surfaces returning 503.
			var otelStore *otelstore.ClickHouseStore
			if dsn := os.Getenv("CLICKHOUSE_DSN"); dsn != "" {
				s, err := openOTelStore(ctx, dsn)
				if err != nil {
					slog.WarnContext(ctx, "ClickHouse unreachable at startup; CI trace viewer disabled (503)", "component", "daemon", "err", err)
				} else {
					otelStore = s
					defer func() { _ = otelStore.Close() }()
				}
			} else {
				slog.WarnContext(ctx, "CLICKHOUSE_DSN unset; CI trace viewer disabled (503)", "component", "daemon")
			}

			// Forge API usage panel reads agentloop's own counter back from
			// VictoriaMetrics (issue #645): its OTLP metrics are remote-written
			// there, not into otelhouse's ClickHouse, which now keeps only logs
			// and traces. An unset URL leaves ForgeUsage nil and the panel 503s.
			var forgeUsage forgeusage.Store
			if vmURL := os.Getenv("VICTORIAMETRICS_URL"); vmURL != "" {
				forgeUsage = forgeusage.OpenVictoriaMetrics(vmURL)
			} else {
				slog.WarnContext(ctx, "VICTORIAMETRICS_URL unset; forge API usage panel disabled (503)", "component", "daemon")
			}

			// The query workbench reads through the same DSN (see openExplore).
			var exploreHandler http.Handler
			if dsn := os.Getenv("CLICKHOUSE_DSN"); dsn != "" {
				explorer, err := openExplore(ctx, dsn, resolvedData)
				if err != nil {
					slog.WarnContext(ctx, "open explore workbench failed; query workbench disabled", "component", "daemon", "err", err)
				} else {
					exploreHandler = explorer.Handler()
					defer func() { _ = explorer.Close() }()
				}
			}

			// Per-loop forge mirrors live for the daemon's lifetime (PV-backed
			// SQLite + a Reconciler goroutine per loop), fetched per tick by the
			// scheduler and marked dirty by the webhook handler. See issue #329.
			if webhookSecret == "" {
				slog.WarnContext(ctx, "AGENTLOOP_WEBHOOK_SECRET unset; webhook auto-install disabled (deliveries will 401)", "component", "daemon")
			}
			mirrors := newMirrorRegistry(ctx, resolvedData, reg, webhookBaseURL, webhookSecret)
			defer mirrors.Close()

			// Hourly lost-hint backstop: re-list each loop's watched labels so a
			// dropped webhook (notably discovery of newly-labelled work)
			// self-corrects within the hour instead of waiting for a restart.
			go mirrors.RunResyncLoop(ctx)

			// markDirty turns a verified webhook into mirror cache-invalidation
			// hints via the mirror registry. See mirrorRegistry.MarkDirtyFromWebhook
			// for the state-based self-echo suppression (#630, #810).
			markDirty := mirrors.MarkDirtyFromWebhook

			// webhookHint extracts the affected issue / PR number from a
			// verified webhook envelope and records it on the per-loop hint
			// accumulator so the next tick can short-circuit the per-prompt
			// PR-feedback / CI-gate / auto-merge polls. Resolving a CI head
			// SHA to a PR goes through the same mirror lookup the dirty path
			// uses, so an unmirrored CI event simply yields no targeted hint
			// (the loop wake above still fires).
			webhookHint := func(loopName string, ev webhook.Event, body []byte) {
				var resolve webhook.PRResolver
				if m := mirrors.mirrorFor(loopName); m != nil {
					resolve = m.ResolvePR
				}
				h, ok := webhook.WebhookHint(ev, body, resolve)
				if !ok {
					return
				}
				if h.Issue > 0 {
					hints.add(loopName, h.Issue)
				}
				if h.PR > 0 {
					hints.addPR(loopName, h.PR)
				}
			}

			// Per-user forge PATs are sealed at rest with this daemon-wide
			// AES-256 key (issue #448). The key is required: both an unset and
			// a malformed key are hard configuration errors rather than a
			// silent downgrade to disabled forge-identity endpoints.
			tokenEncKey, err := store.ParseEncryptionKey(os.Getenv("AGENTLOOP_TOKEN_ENC_KEY"))
			if err != nil {
				return fmt.Errorf("AGENTLOOP_TOKEN_ENC_KEY: %w", err)
			}
			if len(tokenEncKey) == 0 {
				return fmt.Errorf("AGENTLOOP_TOKEN_ENC_KEY is required (generate one with `openssl rand -base64 32`)")
			}

			// API tokens declared in the environment rather than minted through
			// the API (issue #1386), so an unattended consumer can be provisioned
			// declaratively — minting needs a WebAuthn session, which no
			// automation has. Only the SHA-256 of each plaintext is declared, so
			// this value is not itself a usable credential. Opt-in: unset means
			// no bootstrap tokens. A malformed value is a hard startup error, not
			// a skipped entry, so a typo cannot surface later as a mystery 401.
			// Declared tokens, inline or from a file. The file form is re-read as it
			// changes, so a rotation or revocation needs no restart; the inline form
			// cannot be, since env vars are fixed for a container's lifetime.
			inlineDecl := os.Getenv("AGENTLOOP_BOOTSTRAP_TOKENS")
			// Trimmed: a whitespace-only value would otherwise count as "set" and
			// send the daemon down the file path with a path of spaces.
			declFile := strings.TrimSpace(os.Getenv("AGENTLOOP_BOOTSTRAP_TOKENS_FILE"))
			if inlineDecl != "" && declFile != "" {
				return fmt.Errorf("set AGENTLOOP_BOOTSTRAP_TOKENS or AGENTLOOP_BOOTSTRAP_TOKENS_FILE, not both: " +
					"a precedence rule here would be silently forgotten, and the two forms differ in whether " +
					"a change needs a restart")
			}
			bootstrapTokens, err := store.ParseBootstrapTokens(inlineDecl)
			if err != nil {
				return fmt.Errorf("AGENTLOOP_BOOTSTRAP_TOKENS: %w", err)
			}

			// v2 config-in-DB (issue #687): the config DB is the sole source of
			// truth for the daemon. Opened once and shared with the tick engine,
			// the Web UI edit surface and the read-only Data helpers so every
			// code path observes the same repo set.
			repoStore, err := configdb.Open(dbPath)
			if err != nil {
				return fmt.Errorf("daemon: open --config-db %q: %w", dbPath, err)
			}
			defer func() { _ = repoStore.Close() }()
			if forgeTokens != nil {
				forgeTokens.setLoader(repoStore.LoadOne)
			}
			if err := reseedBuiltinPrompts(cmd.Context(), repoStore, "daemon"); err != nil {
				return fmt.Errorf("daemon: reseed built-in prompts: %w", err)
			}

			// The Web UI read path enriches each IssueView with the issue's
			// current labels + body from the loop's forge mirror, so the SPA can
			// show state-appropriate action buttons and render the plan body.
			uiData := webui.NewData(repoStore, resolvedData)
			uiData.IssueMirror = mirrors.issueMirrorRow
			uiData.IssueMirrorAll = mirrors.issueMirrorRows
			// Mirrored comment thread, read on the issue-detail page to surface
			// why an escalated issue was moved to NeedSupervisor (issue #1317).
			uiData.IssueComments = mirrors.issueComments
			// Webhook wiring status — surfaced by the SPA as a "no webhook
			// wired" warning when auto-install failed or the daemon has no
			// webhook base-URL / secret configured (issue #713). An arriving
			// verified delivery (OnWebhookVerified below) overrides it: the
			// hook is demonstrably wired then, whatever the install said
			// (issue #964).
			uiData.WebhookStatus = mirrors.webhookStatusFor
			// PR mirror lookup + credential helper feed the Web UI's PR-diff
			// endpoint so the SPA can render a diff without a forge round-trip
			// (issue #679).
			uiData.PRLookup = mirrors.prForIssue
			// PR-state lookup feeds the issue-list PR column so a reviewer can
			// tell at a glance whether the linked PR is open, merged or closed
			// (issue #926).
			uiData.PRState = mirrors.prState
			uiData.HelperCmd = helperCmd()

			// Built before webui.New so the declarations can be validated: a
			// bootstrap token naming a registered passkey operator would let the
			// credential act with that human's decrypted forge identity, so it is
			// a fatal misconfiguration rather than something to serve.
			bootstrapOpt := store.WithBootstrapTokens(time.Now(), bootstrapTokens)
			if declFile != "" {
				bootstrapOpt = store.WithBootstrapTokenFile(time.Now(), declFile)
			}
			webuiStore, err := openWebUIStore(resolvedData, repoStore, bootstrapOpt)
			if err != nil {
				return fmt.Errorf("daemon: %w", err)
			}
			go runWebUICleanup(cmd.Context(), webuiStore)
			if err := webuiStore.ValidateBootstrapTokens(); err != nil {
				return fmt.Errorf("bootstrap tokens: %w", err)
			}

			client, err := k8s.NewInClusterClient()
			if err != nil {
				return fmt.Errorf("daemon: %w", err)
			}
			// IDE workspaces (#1516 B1): SandboxClaims against the pools the
			// scheduler keeps next to each loop's workspace template.
			var workspaceMgr webui.WorkspaceManager
			if workspaces {
				workspaceMgr = k8sWorkspaces{client: client}
			}

			s, err := webui.New(webui.Config{
				RPID:                  rpID,
				RPDisplayName:         rpName,
				Origins:               originList,
				SSHAliasPrefix:        sshAliasPrefix,
				Data:                  uiData,
				Store:                 webuiStore,
				OnWebhook:             wake,
				OnRepoPush:            wakeRepoTrigger,
				OnWebhookVerified:     mirrors.noteWebhookDelivery,
				OnIssueActivity:       wakeIssue,
				OnIssueOpened:         ackOpened,
				OnWebhookDirty:        markDirty,
				OnWebhookHint:         webhookHint,
				OnAlert:               newAlertReceiver(repoStore, reg, wakeIssue),
				MirrorApplyLabels:     mirrors.applyIssueLabels,
				MirrorApplyIssueState: mirrors.applyIssueState,
				DefaultWebhookSecret:  webhookSecret,
				Metrics:               reg,
				RateLimits:            rateLimits,
				ForgeAuth:             forgeAuth,
				OTelStore:             otelStore,
				ForgeUsage:            forgeUsage,
				TokenEncKey:           tokenEncKey,
				SPA:                   resolveSPA("daemon"),
				Docs:                  resolveDocs("daemon"),
				Explore:               exploreHandler,
				ConfigDB:              repoStore,
				// Inline "add repo" onboarding (issue #700). Runs the write-access
				// probe, label ensure and webhook install synchronously so POST
				// /api/v1/repos surfaces a precise 502 with the fix instead of
				// leaving the operator to discover the failure on the next tick.
				RepoOnboarder: newRepoOnboarder(webhookBaseURL, webhookSecret, reg),
				// Inline "remove repo" cleanup (issue #706). Uninstalls the
				// forge webhook best-effort so DELETE /api/v1/repos/{name}
				// leaves the forge in a clean state; a failure here is logged
				// but never fails the delete.
				RepoOffboarder: newRepoOffboarder(webhookBaseURL, webhookSecret),
				Workspaces:     workspaceMgr,
				// Pause workspaces without an SSH tunnel (#1551 stage C).
				WorkspaceIdleTimeout: wsIdle,
			})
			if err != nil {
				return err
			}
			go s.RunWorkspaceIdle(ctx)

			ln, err := net.Listen("tcp", addr)
			if err != nil {
				return err
			}
			slog.InfoContext(ctx, "web UI listening",
				"component", "daemon", "addr", ln.Addr(), "rp_id", rpID, "origins", originList)

			// Ticker for periodic ticks. With forge webhooks waking the loop
			// on relevant events, the periodic tick is the long-interval
			// safety net (covers cooldown expiry, idle-alert window, missed
			// webhook deliveries and CI states from providers that do not
			// deliver checks).
			ticker := time.NewTicker(interval)
			defer ticker.Stop()

			// Trigger the first tick immediately (the v2 config DB is opened
			// synchronously above, so no need to wait for a git-sync sidecar
			// to populate the loop dir before the first tick like v1 did).
			tickChan <- struct{}{}

			// Periodic tick scheduler
			go func() {
				for {
					select {
					case <-ctx.Done():
						return
					case <-ticker.C:
						// Record that a full pass is due BEFORE queueing, so
						// it survives the token being collapsed into one that
						// is already queued.
						periodicDue.Store(true)
						select {
						case tickChan <- struct{}{}:
						default:
							// A tick is already queued; periodicDue makes it a
							// full pass rather than losing this round.
						}
					}
				}
			}()

			// Job-completion wake (issue #1287): a k8s watch streams worker Job
			// events and wakes the owning loop the moment a Job reaches a
			// terminal state, so a finished run is finalized within seconds
			// instead of on the next ≤--interval tick. It reuses the same
			// loop-scoped wake webhooks use (markLoopOnly), so only the
			// completed Job's loop is scanned. Unlike the runstore
			// output-closed callback above (which fires only when a PV-free
			// worker actually wrote output.json), the watch also fires on a
			// crash / timeout / OOM / unschedulable Pod and regardless of the
			// storage backend, which is exactly when the "run did not produce a
			// reply" note matters most.
			wakeJobDone := func(loopName string) {
				slog.Info("worker job completed; queueing tick", "component", "daemon", "loop", loopName)
				hints.markLoopOnly(loopName)
				queueTick()
			}
			go watchJobCompletions(ctx, client, wakeJobDone)

			schedOpts := schedulerOpts{
				DataDir:      resolvedData,
				ConfigDB:     repoStore,
				JobTemplate:  jobTemplate,
				WorkerBinary: workerBinary,
				Metrics:      reg,
				RateLimits:   rateLimits,
				ForgeAuth:    forgeAuth,
				Mirrors:      mirrors,
				// PV-free worker dispatch (issue #1089). The leader hosts the
				// RunStore server and tells each worker how to reach it:
				// RUNSTORE_ENDPOINT is the leader's in-cluster Service DNS, from
				// the daemon's env. Workers no longer get RUNSTORE_TOKEN: they
				// present a Pod-bound token (#1540).
				RunStoreEndpoint: os.Getenv("RUNSTORE_ENDPOINT"),
				// Every worker sends model requests through the model proxy
				// (#1585) when --model-proxy-worker-url is set.
				ModelProxyURL: modelProxy.workerURL,
				// Workers take per-repo GitHub App tokens from the leader when
				// the App is configured (#1623).
				ForgeTokenFromLeader: forgeTokens != nil,
				// IDE workspaces (#1516, A2): keep one SandboxTemplate per loop
				// in step with its worker environment.
				WorkspaceTemplates:       workspaces,
				WorkspaceOwnerDeployment: wsOwner,
				WorkspaceStorage:         wsStorage,
				// Prebuilt devcontainer images (#1516, A3) and the registry
				// envbuilder caches and pushes to.
				DevcontainerPrebuild:  prebuild,
				EnvbuilderCacheRepo:   cacheRepo,
				EnvbuilderCacheSecret: cacheSecret,
			}
			factory, err := schedulerDispatcherFactory(ctx, client, schedOpts)
			if err != nil {
				return err
			}

			// Tick worker
			go func() {
				for {
					select {
					case <-ctx.Done():
						return
					case <-tickChan:
						slog.InfoContext(ctx, "starting agent loop tick", "component", "daemon")
						drained, loopOnly := hints.drain()
						opened, _ := openedHints.drain()
						if periodicDue.Swap(false) {
							// The safety net is what guarantees every loop gets
							// a complete pass; a webhook hint that happened to
							// land in the same window must not shrink it.
							widenToFullTick(drained)
							loopOnly = false
						}
						if err := tickOnce(ctx, schedOpts, factory, drained, loopOnly, opened); err != nil {
							slog.ErrorContext(ctx, "agent loop tick failed", "component", "daemon", "err", err)
						} else {
							slog.InfoContext(ctx, "agent loop tick completed successfully", "component", "daemon")
						}
					}
				}
			}()

			webErr := runWebUI(ctx, ln, s)
			// SIGTERM (a daemon rollout) cancelled ctx and unblocked runWebUI.
			// The runstore gRPC server goroutine keeps serving as long as this
			// process lives, so before exiting we keep it up while in-flight
			// worker runs finish saving — a rollout then no longer tears the
			// runstore out from under an active run (#1228 root cause A). Bounded
			// by RUNSTORE_DRAIN_TIMEOUT so a stuck run can't block the rollout;
			// runs that outlast it fall back to the worker-side reconnect. A no-op
			// when idle (drains on the first poll) or when the env is unset.
			drainInflightWorkers(ctx, client)
			return webErr
		},
	}
	cmd.Flags().StringVar(&dataDir, "repo-data", "", "path to the runtime data directory; default: "+dataDirFlagHelp)
	cmd.Flags().StringVar(&configDB, "config-db", "", "path to the v2 config SQLite database (source of truth for the repo set); default: "+configDBFlagHelp)
	// daemon runs in-cluster only (RequireInCluster above), where a loopback
	// bind is unreachable by any Service, so default to 0.0.0.0. `serve` keeps
	// 127.0.0.1 for local dev. See issue #1354.
	cmd.Flags().StringVar(&addr, "addr", "0.0.0.0:8080", "TCP address to listen on")
	registerPasskeyFlags(cmd, &rpID, &rpName)
	cmd.Flags().StringVar(&origins, "origins", "", "comma-separated list of allowed browser origins (e.g. http://localhost:8080)")
	cmd.Flags().DurationVar(&interval, "interval", time.Hour, "safety-net interval between scheduled agent loop ticks (webhooks wake the loop in between)")
	cmd.Flags().StringVar(&jobTemplate, "job-template", defaultJobTemplateConfigMap, "ConfigMap name holding the worker PodSpec template")
	cmd.Flags().StringVar(&workerBinary, "worker-binary", "", "path the worker Pod runs agentloop from; empty uses the leader's own path. Set to the inject-agentloop target (e.g. /agentloop-bin/agentloop) to use the injected binary regardless of worker image")
	cmd.Flags().StringVar(&webhookBaseURL, "webhook-base-url", "", "public base URL the forge delivers webhooks to (e.g. https://agentloop.example.com); empty uses the first --origins entry. Hooks are auto-installed at <base>/webhooks/<loop> when AGENTLOOP_WEBHOOK_SECRET is set")
	cmd.Flags().StringVar(&runstoreAddr, "runstore-addr", "0.0.0.0:8090", "TCP address the RunStore gRPC server listens on (PV-free workers dial it; issue #1089)")
	cmd.Flags().StringVar(&modelProxy.addr, "model-proxy-addr", "",
		"TCP address of the model proxy (e.g. 0.0.0.0:8091): workers send model requests here, and it forwards them to --model-proxy-upstream with the API key from "+modelproxy.APIKeyEnv+", so the key never enters a worker Pod (#1585). Empty: off")
	cmd.Flags().StringVar(&modelProxy.upstream, "model-proxy-upstream", "",
		"provider base URL the model proxy forwards to, without /v1: https://api.anthropic.com or https://openrouter.ai/api. Required with --model-proxy-addr")
	cmd.Flags().StringVar(&modelProxy.workerURL, "model-proxy-worker-url", "",
		"URL workers reach the model proxy at (e.g. http://agentloop-runstore.agentloop.svc:8091). Set: every worker uses the proxy and none gets the leader's Claude subscription credential. Empty: only workers whose -env Secret sets "+k8s.ModelProxyURLEnv+" use it. Needs --model-proxy-addr")
	cmd.Flags().BoolVar(&prebuild, "devcontainer-prebuild", false, "build each devcontainer-mode loop's devcontainer once in a prebuild Job, tag the image in the envbuilder cache repo, and run workers and IDE workspaces from it instead of building with envbuilder on every start. Needs pods/log and the cache Secret readable by the daemon")
	cmd.Flags().StringVar(&cacheRepo, "envbuilder-cache-repo", "", "registry repo (host/path, no tag) you own and can push to, for envbuilder's layer cache and prebuilt devcontainer images; empty means no layer cache (envbuilder builds from scratch every run). Required by --devcontainer-prebuild")
	cmd.Flags().StringVar(&cacheSecret, "envbuilder-cache-secret", "", "kubernetes.io/dockerconfigjson Secret with push access to --envbuilder-cache-repo; empty means ghcr-pull")
	cmd.Flags().StringVar(&sshAliasPrefix, "ssh-alias-prefix", os.Getenv("AGENTLOOP_SSH_ALIAS_PREFIX"),
		"prefix of ssh host aliases for IDE workspaces (<prefix>--<repo>--<workspace>); default: the public origin's host, e.g. agentloop.example.com (env AGENTLOOP_SSH_ALIAS_PREFIX)")
	cmd.Flags().StringVar(&wsStorage.Class, "workspace-storage-class", "",
		"StorageClass of the PVC that keeps a workspace's /data (checkout and HOME) across Pods; default: the cluster's default StorageClass; on Liqo virtual nodes use liqo")
	cmd.Flags().StringVar(&wsStorage.DataSize, "workspace-data-size", "10Gi", "size of a workspace's /data PVC (checkout and HOME)")
	cmd.Flags().DurationVar(&wsIdle, "workspace-idle-timeout", 2*time.Hour,
		"pause an IDE workspace after this long without an open SSH tunnel; it resumes on the next connect (0: never)")
	cmd.Flags().BoolVar(&wsStorage.Disabled, "workspace-ephemeral", false,
		"keep workspaces' /data on emptyDir (lost with the Pod), as before #1551")
	cmd.Flags().StringVar(&wsOwner, "workspace-owner-deployment", os.Getenv("AGENTLOOP_WORKSPACE_OWNER_DEPLOYMENT"),
		"the daemon's own Deployment (in its namespace); it owns the SandboxTemplates, so they are deleted with agentloop. Required with --workspace-templates; needs get on that Deployment (env AGENTLOOP_WORKSPACE_OWNER_DEPLOYMENT)")
	cmd.Flags().BoolVar(&workspaces, "workspace-templates", false, "keep one agent-sandbox SandboxTemplate per loop (agentloop-workspace-<loop>) in step with the loop's worker Pod environment, for IDE workspaces. Needs the agent-sandbox CRDs in the daemon's cluster and sandboxtemplates RBAC")
	cmd.Flags().StringVar(&debugAddr, "debug-addr", "", "TCP address to serve net/http/pprof on (e.g. 127.0.0.1:6060); empty disables it. Never bind this to a public interface -- pprof exposes stacks, the command line and heap contents")
	return cmd
}

// logStartupBuildInfo writes a single line identifying the running build so an
// operator inspecting the daemon log can tell which build is deployed.
func logStartupBuildInfo() {
	slog.Info("starting", "component", "daemon", "build", buildinfo.Get().String())
}

// recordInstallHistory appends a row to <dataDir>/install-history.json when
// the running commit is new. The container restarts on every image
// digest change (see KUBERNETES.md), and the Web UI's /changelog page reads
// this file to answer "which commit was live at which date". Called at
// startup for daemon and scheduler modes.
//
// Errors are logged but never fatal — a broken install-history file must not
// keep the daemon from serving traffic. The empty-commit path (VCS info
// stripped at build) is treated as a no-op.
func recordInstallHistory(dataDir string) {
	if dataDir == "" {
		return
	}
	host, _ := os.Hostname()
	info := buildinfo.Get()
	path := filepath.Join(dataDir, installhist.Filename)
	if _, err := installhist.Record(path, info.Commit, info.Version, host, time.Now()); err != nil {
		slog.Warn("install history record failed", "component", "daemon", "path", path, "err", err)
	}
}

// openOTelStore returns the ClickHouse-backed otelstore the CI trace/log viewer
// renders from. The caller treats ClickHouse as a soft dependency (issue
// #1036): an empty DSN or an unreachable ClickHouse disables these surfaces
// instead of failing startup. Retention is handled by
// otelhouse's ClickHouse TTL, not by the daemon.
//
// The forge API usage panel no longer shares this store: its metric counter
// moved to VictoriaMetrics (see forgeusage.VictoriaMetrics), so metrics are no
// longer read out of ClickHouse.
func openOTelStore(ctx context.Context, dsn string) (*otelstore.ClickHouseStore, error) {
	if dsn == "" {
		return nil, fmt.Errorf("daemon: CLICKHOUSE_DSN is required (no fallback; agentloop depends on the otelhouse ClickHouse infra)")
	}
	store, err := otelstore.OpenClickHouse(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("daemon: open otel store: %w", err)
	}
	slog.InfoContext(ctx, "CI viewer reading OTel data from ClickHouse", "component", "daemon")
	return store, nil
}

// openExplore builds otelhouseview's query workbench, which the Web UI mounts
// at /explore behind its session auth.
//
// It gets the same CLICKHOUSE_DSN the CI viewer already uses, and that is the
// whole tenancy story: the DSN's ClickHouse user decides which rows a query
// can see, and its server-side settings profile caps what any single query may
// cost. otelhouse can pin a <tenant>_ro user to its tenant's rows with row
// policies; it can also grant it every row (the reference deployment does for
// agentloop_ro, gitops#1045), and then everyone logged into the Web UI can
// read every tenant's logs and traces through /explore. agentloop deliberately
// filters nothing itself — a predicate in Go would look like a security
// boundary without being one.
//
// Saved queries live in their own SQLite file beside the config DB on the
// tenant's PVC: per-tenant and durable, like everything else in that directory.
func openExplore(ctx context.Context, dsn, dataDir string) (*explore.Service, error) {
	svc, err := explore.New(ctx, explore.Config{
		DSN:       dsn,
		StorePath: filepath.Join(dataDir, "explore.db"),
		Prefix:    webui.ExplorePrefix,
	})
	if err != nil {
		return nil, fmt.Errorf("open explore workbench: %w", err)
	}
	slog.InfoContext(ctx, "query workbench mounted", "component", "daemon", "path", webui.ExplorePrefix)
	return svc, nil
}

// newRepoPushWake builds the OnRepoPush callback: record a push hint for the
// loop and queue a tick. Named rather than inline so the contract — a push
// narrows the tick it queues, and nothing else — is testable without standing
// up the whole daemon (issue #1224).
func newRepoPushWake(hints *tickHints, queueTick func()) func(string) {
	return func(loopName string) {
		slog.Info("push webhook received; queueing repo-trigger scan", "component", "daemon", "loop", loopName)
		hints.markRepoTrigger(loopName)
		queueTick()
	}
}

// workerJobSelector matches worker Job objects (see dispatcher labels), used to
// count in-flight runs during a shutdown drain and to scope the Job-completion
// watch to agentloop's own workers.
const workerJobSelector = "app.kubernetes.io/name=agentloop-worker"

// watchBaseBackoff / watchMaxBackoff bound the Job-completion watch's reconnect
// delay. The watch reconnects after every stream end — the API server closes an
// idle watch after a few minutes, so reconnects are routine — so a small base
// keeps latency low while an exponential climb to the cap keeps a persistently
// failing API server from being hammered (the main correctness concern with a
// long-lived watch, issue #1287).
const (
	watchBaseBackoff = 1 * time.Second
	watchMaxBackoff  = 30 * time.Second
)

// watchJobCompletions streams worker Job events for the daemon's lifetime and
// wakes the owning loop when a Job reaches a terminal state, so a finished run
// is finalized within seconds instead of on the next periodic tick (issue
// #1287). It reconnects after every stream end with an exponential backoff that
// resets on a clean end (an idle-watch close) and climbs on an error, and stops
// when ctx is cancelled. The dedup set lives across reconnects so each
// completed Job wakes its loop at most once despite the several MODIFIED frames
// Kubernetes emits as a Job winds down (and the re-ADDED frames a reconnect
// replays); DELETED frames drop the entry once the TTL controller GCs the Job,
// keeping the set bounded.
func watchJobCompletions(ctx context.Context, client *k8s.Client, wake func(string)) {
	woken := make(map[string]bool)
	backoff := watchBaseBackoff
	for ctx.Err() == nil {
		err := streamJobCompletions(ctx, client, woken, wake)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			slog.WarnContext(ctx, "worker job watch ended; reconnecting", "component", "daemon", "backoff", backoff, "err", err)
		} else {
			backoff = watchBaseBackoff // clean end (idle-watch close): reconnect promptly
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if err != nil {
			if backoff *= 2; backoff > watchMaxBackoff {
				backoff = watchMaxBackoff
			}
		}
	}
}

// streamJobCompletions runs one WatchJobs stream, forwarding each event to
// handleJobCompletionEvent, and returns when the stream ends (nil / error) or
// ctx is cancelled. Split out so the reconnect/backoff policy stays in
// watchJobCompletions and this stays a thin pump. WatchJobs sends every event
// on ch before returning its result on errc, so no completion is lost when the
// stream ends, and its ctx-aware send means the goroutine cannot leak.
func streamJobCompletions(ctx context.Context, client *k8s.Client, woken map[string]bool, wake func(string)) error {
	ch := make(chan k8s.JobEvent)
	errc := make(chan error, 1)
	go func() { errc <- client.WatchJobs(ctx, client.Namespace, workerJobSelector, ch) }()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev := <-ch:
			handleJobCompletionEvent(ev, woken, wake)
		case err := <-errc:
			return err
		}
	}
}

// handleJobCompletionEvent wakes a Job's loop the first time the Job is seen in
// a terminal state. A DELETED event drops the Job's dedup entry (the TTL
// controller GC'd it), keeping woken bounded. A Job that is still running, has
// no name, or carries no agentloop.io/loop label is ignored. Gating on
// Done() || Failed>0 means a crashed / timed-out / OOM'd worker wakes finalize
// too, not just a cleanly-completed one — which is when the "run did not
// produce a reply" note matters most (issue #1287).
func handleJobCompletionEvent(ev k8s.JobEvent, woken map[string]bool, wake func(string)) {
	name := ev.Job.Metadata.Name
	if ev.Type == "DELETED" {
		delete(woken, name)
		return
	}
	if name == "" || woken[name] {
		return
	}
	if !ev.Job.Status.Done() && ev.Job.Status.Failed == 0 {
		return
	}
	loop := ev.Job.Metadata.Labels["agentloop.io/loop"]
	if loop == "" {
		return
	}
	woken[name] = true
	wake(loop)
}

// drainInflightWorkers keeps the process — and therefore the runstore gRPC
// server goroutine — alive after SIGTERM until no worker Job has an active Pod,
// so a daemon rollout lets in-flight runs finish against the runstore instead of
// losing it mid-run (#1228 root cause A). It is bounded by RUNSTORE_DRAIN_TIMEOUT
// (a Go duration; unset or <=0 disables draining) so a long or stuck run cannot
// block the rollout; runs that outlast the window fall back to the worker's
// reconnect. SIGTERM already cancelled ctx, so the poll runs on a detached
// context. terminationGracePeriodSeconds must exceed the timeout, else the pod
// is SIGKILLed mid-drain (which degrades gracefully to the reconnect path).
func drainInflightWorkers(ctx context.Context, client *k8s.Client) {
	timeout, err := time.ParseDuration(os.Getenv("RUNSTORE_DRAIN_TIMEOUT"))
	if err != nil || timeout <= 0 {
		return
	}
	base := context.WithoutCancel(ctx)
	countActive := func(c context.Context) (int, error) {
		lctx, cancel := context.WithTimeout(c, 10*time.Second)
		defer cancel()
		jobs, err := client.ListJobs(lctx, client.Namespace, workerJobSelector)
		if err != nil {
			return 0, err
		}
		active := 0
		for _, j := range jobs {
			if j.Status.Active > 0 {
				active++
			}
		}
		return active, nil
	}
	drainLoop(base, countActive, timeout, 3*time.Second)
}

// drainLoop polls countActive until it reports zero in-flight workers or timeout
// elapses, whichever comes first. Split from drainInflightWorkers so the poll
// behaviour is testable without a live Kubernetes API.
func drainLoop(ctx context.Context, countActive func(context.Context) (int, error), timeout, poll time.Duration) {
	slog.Info("runstore drain: holding the runstore up for in-flight workers", "timeout", timeout)
	deadline := time.Now().Add(timeout)
	for {
		active, err := countActive(ctx)
		if err != nil {
			slog.Warn("runstore drain: counting in-flight workers failed; ending drain", "err", err)
			return
		}
		if active == 0 {
			slog.Info("runstore drain: no in-flight workers; shutting down")
			return
		}
		if !time.Now().Before(deadline) {
			slog.Warn("runstore drain: timed out with workers still in-flight; shutting down (they rely on reconnect)", "active", active)
			return
		}
		slog.Info("runstore drain: waiting for in-flight workers", "active", active)
		time.Sleep(poll)
	}
}

// validatePrebuildCacheRepo refuses --devcontainer-prebuild without
// --envbuilder-cache-repo: prebuilt images are pushed to and tagged in that
// repo, and there is no default repo to guess (#1012).
func validatePrebuildCacheRepo(prebuild bool, cacheRepo string) error {
	if prebuild && cacheRepo == "" {
		return errors.New("--devcontainer-prebuild needs --envbuilder-cache-repo, a registry repo (host/path) you own and can push to, where prebuilt devcontainer images are stored")
	}
	return nil
}
