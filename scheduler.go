package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	forges "github.com/git-pkgs/forge"
	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/forgetoken"
	"github.com/guettli/agentloop/internal/gitcred"
	"github.com/guettli/agentloop/internal/k8s"
	"github.com/guettli/agentloop/internal/loop"
	"github.com/guettli/agentloop/internal/metrics"
	"github.com/guettli/agentloop/internal/notify"
	"github.com/guettli/agentloop/internal/ratelimits"
	"github.com/guettli/agentloop/internal/runstore"
	"github.com/guettli/agentloop/internal/tracker"
)

// globalHelperMu serialises global git credential-helper repair across loops:
// concurrent ticks for repos on the same host would otherwise race on the shared
// global git config file and fail with a lock error. globalHelperDone records
// the hosts already repaired this process so the git commands run once per host.
var (
	globalHelperMu   sync.Mutex
	globalHelperDone = map[string]bool{}
)

// configErrMu guards configErrLogged, which dedups the per-repo "cannot tick
// for a config reason" ERROR: an unconfigured repo (e.g. one added through the
// Web UI before issue #969, whose acpx-config never reached the DB) would
// otherwise log an identical ERROR — and fail the aggregate daemon tick — on
// every --interval forever. The value is the last message logged for the repo
// so a changed config re-logs. Cleared implicitly by process restart; a repo
// that starts ticking simply never logs again.
var (
	configErrMu     sync.Mutex
	configErrLogged = map[string]string{}
)

// logConfigErrorOnce logs msg for repo at most once until msg changes, mirroring
// the "log a one-line diagnostic and skip the tick" handling ErrRepoHostMismatch
// gets below. A config error is not transient: retrying it every tick just
// re-spams the log, so the caller skips the repo (returns nil) after logging.
func logConfigErrorOnce(ctx context.Context, repo, msg string) {
	configErrMu.Lock()
	defer configErrMu.Unlock()
	if configErrLogged[repo] == msg {
		return
	}
	configErrLogged[repo] = msg
	slog.ErrorContext(ctx, "loop cannot tick until its config is fixed; skipping",
		"component", "loop", "loop", repo, "err", msg)
}

// defaultSchedulerInterval is the time between two scheduled ticks the
// long-running scheduler runs. With forge webhooks waking the daemon in
// between, this is the safety-net cadence (cooldown expiry, idle-alert
// window, missed/dropped events). Webhook delivery is not yet wired in
// `scheduler` mode under Kubernetes, so a busy in-cluster install can
// still pass --interval=5m to keep the historical cadence.
const defaultSchedulerInterval = time.Hour

// defaultLeaseName is the Lease object the scheduler campaigns on. Operators
// can override with --lease-name when running multiple agentloop instances
// in the same namespace (e.g. staging + prod). The default matches the
// Deployment name in the recommended manifest.
const defaultLeaseName = "agentloop"

// defaultJobTemplateConfigMap is the ConfigMap the scheduler reads the worker
// PodSpec from. It must live in the same namespace as the leader Pod.
const defaultJobTemplateConfigMap = "agentloop-job-template"

// newSchedulerCmd is the long-running entrypoint. It joins a Lease-based
// leader election with its peers, and only the leader actually runs ticks.
// Each tick dispatches per-issue agents as batch/v1.Jobs, so the agent process
// lives in a worker Pod instead of the leader's process tree.
//
// On SIGTERM or loss of leadership the scheduler stops scheduling new ticks
// but does not interrupt an in-flight tick — each tick is short and may be
// aborted at the next signal-check.
func newSchedulerCmd() *cobra.Command {
	var (
		dataDir      string
		configDB     string
		interval     time.Duration
		leaseName    string
		jobTemplate  string
		workerBinary string
	)
	cmd := &cobra.Command{
		Use:           "scheduler",
		Short:         "Run agentloop as a long-lived scheduler (Kubernetes leader election)",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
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
			store, err := configdb.Open(dbPath)
			if err != nil {
				return fmt.Errorf("scheduler: open --config-db %q: %w", dbPath, err)
			}
			defer func() { _ = store.Close() }()
			if err := reseedBuiltinPrompts(cmd.Context(), store, "scheduler"); err != nil {
				return fmt.Errorf("scheduler: reseed built-in prompts: %w", err)
			}
			return runScheduler(cmd.Context(), schedulerOpts{
				DataDir:      resolvedData,
				ConfigDB:     store,
				Interval:     interval,
				LeaseName:    leaseName,
				JobTemplate:  jobTemplate,
				WorkerBinary: workerBinary,
			})
		},
	}
	cmd.Flags().StringVar(&dataDir, "repo-data", "", "path to the runtime data directory (clones, metadata); default: "+dataDirFlagHelp)
	cmd.Flags().StringVar(&configDB, "config-db", "", "path to the v2 config SQLite database (source of truth for the repo set); default: "+configDBFlagHelp)
	cmd.Flags().DurationVar(&interval, "interval", defaultSchedulerInterval, "safety-net interval between scheduled ticks (forge webhooks wake the daemon in between)")
	cmd.Flags().StringVar(&leaseName, "lease-name", defaultLeaseName, "Kubernetes Lease object name used for leader election")
	cmd.Flags().StringVar(&jobTemplate, "job-template", defaultJobTemplateConfigMap, "ConfigMap name holding the worker PodSpec template")
	cmd.Flags().StringVar(&workerBinary, "worker-binary", "", "path the worker Pod runs agentloop from; empty uses the leader's own path. Set to the inject-agentloop target (e.g. /agentloop-bin/agentloop) to use the injected binary regardless of worker image")
	return cmd
}

// schedulerOpts groups the scheduler's plumbing for testability.
type schedulerOpts struct {
	DataDir     string
	Interval    time.Duration
	LeaseName   string
	JobTemplate string

	// StorageBackend selects how workers exchange run files with the leader:
	// BackendFS (shared volume, default) or BackendGRPC (PV-free workers dial the
	// leader's RunStore; issue #1089). In grpc mode the dispatcher factory stamps
	// each loop's JobDispatcher with a GRPCWorkerConfig.
	StorageBackend runstore.Backend
	// RunStoreEndpoint is the gRPC address PV-free workers dial (the leader's
	// in-cluster Service); RunStoreToken is the bearer token they present. Both
	// are read from the daemon's env and used only when StorageBackend is grpc.
	RunStoreEndpoint string
	RunStoreToken    string

	// ConfigDB is the v2 "config in the DB" store the tick reads its repo set
	// from (issue #661). Required: the v1 file loader is gone (issue #687), so
	// the daemon has no source of truth if this is nil.
	ConfigDB *configdb.Store

	// WorkerBinary is the path the worker Pod runs as argv[0] (agentloop
	// run-issue …). Empty falls back to the leader's own os.Executable() path,
	// which only works when the worker image carries the binary at the same
	// path. Set it to the path the inject-agentloop init-container writes (e.g.
	// /agentloop-bin/agentloop) so the injected binary is used regardless of the
	// worker image — the whole point of injecting it.
	WorkerBinary string

	// Metrics is the shared in-memory metrics registry, threaded into each
	// Runner so /metrics observes every loop's counters. nil disables
	// recording — the `agentloop scheduler` mode leaves this unset because it
	// does not serve HTTP.
	Metrics *metrics.Registry

	// RateLimits is the shared in-memory tracker each Runner publishes
	// observed forge rate-limit hits into, so the Web UI banner (issue
	// #511) reflects the current daemon-wide throttle state. nil disables
	// publishing — the standalone `agentloop scheduler` mode leaves it
	// unset because there is no Web UI in that process.
	RateLimits *ratelimits.Tracker

	// ForgeAuth is the shared in-memory tracker each Runner publishes its
	// forge-token health into, so the Web UI banner and the operator alert
	// reflect a 401/expiry outage across every loop (issue #973). nil
	// disables publishing — the standalone `agentloop scheduler` mode leaves
	// it unset because there is no Web UI in that process.
	ForgeAuth *forgetoken.Tracker

	// Mirrors owns the per-loop forgemirror.Mirror + Reconciler for the daemon's
	// lifetime. When set, runLoopWithDispatcher fetches the loop's Tracker from
	// it (a mirror-backed CachedClient) instead of building a bare tracker every
	// tick. nil (e.g. `agentloop scheduler` mode) keeps the direct-tracker path.
	Mirrors *mirrorRegistry
}

// refuseLegacyRepoTree checks for a stray repo/ tree containing config.yaml
// files next to the config DB (or in the current working directory) and, if
// found, returns an operator-facing error explaining that the file layout
// was removed in issue #839. Silent ignore would let a misconfigured
// deployment linger — an operator who kept their legacy repo/ under source
// control needs to see it in the daemon's own logs, not assume the tick pass
// silently absorbed it.
func refuseLegacyRepoTree(dbPath string) error {
	seen := map[string]bool{}
	candidates := []string{}
	if dbPath != "" {
		candidates = append(candidates, filepath.Join(filepath.Dir(dbPath), "repo"))
	}
	if cwd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(cwd, "repo"))
	}
	for _, root := range candidates {
		abs, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		if seen[abs] {
			continue
		}
		seen[abs] = true
		matches, err := filepath.Glob(filepath.Join(abs, "*", "config.yaml"))
		if err != nil {
			continue
		}
		if len(matches) > 0 {
			return fmt.Errorf(
				"scheduler: found legacy repo/ tree at %s containing %d config.yaml file(s); "+
					"that format was removed in issue #839 — delete or move the directory aside "+
					"so the daemon can read all configuration from --config-db (%s), and "+
					"provision repos through the Web UI (\"Add repo\" flow, issue #700)",
				abs, len(matches), dbPath)
		}
	}
	return nil
}

// runScheduler is the scheduler's body, split out so tests can drive it
// directly without a cobra command.
func runScheduler(ctx context.Context, opts schedulerOpts) error {
	if err := k8s.RequireInCluster(); err != nil {
		return fmt.Errorf("scheduler: %w", err)
	}
	client, err := k8s.NewInClusterClient()
	if err != nil {
		return fmt.Errorf("scheduler: %w", err)
	}
	identity := podIdentity()
	slog.InfoContext(ctx, "joining leader election", "component", "scheduler", "identity", identity, "namespace", client.Namespace)

	dispatcherFactory, err := schedulerDispatcherFactory(ctx, client, opts)
	if err != nil {
		return err
	}

	leaseErr := make(chan error, 1)
	go func() {
		leaseErr <- client.RunLeaderElection(ctx, k8s.LeaderElectionConfig{
			Namespace: client.Namespace,
			Name:      opts.LeaseName,
			Identity:  identity,
			OnStartedLeading: func(leaderCtx context.Context) {
				slog.InfoContext(leaderCtx, "became leader; starting tick loop", "component", "scheduler", "interval", opts.Interval)
				if err := tickForever(leaderCtx, opts, dispatcherFactory); err != nil &&
					!errors.Is(err, context.Canceled) {
					slog.ErrorContext(leaderCtx, "tick loop failed", "component", "scheduler", "err", err)
				}
			},
			OnStoppedLeading: func() {
				slog.InfoContext(ctx, "lost leadership; the next acquirer will take over", "component", "scheduler")
			},
		})
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-leaseErr:
		return err
	}
}

// podIdentity returns the lease identity to use for this Pod. POD_NAME is
// expected to be wired via the downward API; we fall back to the hostname
// when it's missing so the scheduler still has a stable identity in tests.
func podIdentity() string {
	if name := os.Getenv("POD_NAME"); name != "" {
		return name
	}
	if host, err := os.Hostname(); err == nil {
		return host
	}
	return fmt.Sprintf("pid-%d", os.Getpid())
}

// dispatcherFactory builds one agent.Dispatcher per loop. Each loop gets its
// own JobDispatcher because the dispatcher carries the loop name in its
// Job-naming.
type dispatcherFactory func(r *config.Repo) (agent.Dispatcher, error)

// schedulerDispatcherFactory builds a factory that yields a fresh
// JobDispatcher per loop, configured against the operator's worker template.
// A missing or malformed template is a hard config error — agentloop has no
// fallback dispatcher.
func schedulerDispatcherFactory(ctx context.Context, client *k8s.Client, opts schedulerOpts) (dispatcherFactory, error) {
	binary := opts.WorkerBinary
	if binary == "" {
		// Back-compat: no explicit path → assume the worker image carries the
		// binary at the same path the leader runs from.
		exe, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("scheduler: resolve agentloop binary path: %w", err)
		}
		binary = exe
	}
	// The worker Pod runs `binary run-issue …` as argv[0]; git in that same
	// container also uses the same path via the per-clone credential.helper.
	// A bare name would be resolved through $PATH — the exact fragility
	// issue #603 fixed on the credential-helper side — so lock the "must be
	// absolute" invariant at the CLI boundary too.
	if !filepath.IsAbs(binary) {
		return nil, fmt.Errorf("scheduler: --worker-binary %q must be an absolute path (a bare name is $PATH-resolved and drifts silently)", binary)
	}
	// Probe the ConfigMap once at startup: a fail-fast missing-template
	// error here is much easier to diagnose than a per-loop start failure.
	var cm struct {
		Data map[string]string `json:"data"`
	}
	path := fmt.Sprintf("/api/v1/namespaces/%s/configmaps/%s", client.Namespace, opts.JobTemplate)
	if err := client.Get(ctx, path, &cm); err != nil {
		if k8s.IsNotFound(err) {
			return nil, fmt.Errorf("scheduler: job template ConfigMap %q not found in namespace %q", opts.JobTemplate, client.Namespace)
		}
		return nil, fmt.Errorf("scheduler: probe job template: %w", err)
	}
	if _, ok := cm.Data["pod-spec.json"]; !ok {
		return nil, fmt.Errorf("scheduler: job template %q has no pod-spec.json key", opts.JobTemplate)
	}
	// Preflight the dispatcher's RBAC once at startup. A missing verb (e.g. the
	// "get secrets" the legacy-secret probe needs) otherwise 403s silently on
	// every dispatch — the 2026-09 outage (gitops#351) wedged the whole fleet
	// this way with no clear signal. Log loudly rather than fail: a transient
	// AuthZ-API error must not take down an otherwise-healthy daemon, and RBAC
	// is normally granted, so a false hard-stop would be its own outage. The
	// per-dispatch checks and the dispatch_failures metric (issue #1331) remain
	// the backstop if a permission is revoked after boot.
	if denied, err := k8s.PreflightDispatchRBAC(ctx, client, client.Namespace); err != nil {
		slog.WarnContext(ctx, "dispatch RBAC preflight could not complete",
			"component", "scheduler", "namespace", client.Namespace, "err", err)
	} else if len(denied) > 0 {
		names := make([]string, len(denied))
		for i, p := range denied {
			names[i] = p.String()
		}
		slog.ErrorContext(ctx, "dispatch RBAC preflight: missing permissions — worker dispatch will fail until the daemon Role grants them",
			"component", "scheduler", "namespace", client.Namespace, "missing", strings.Join(names, ", "))
	} else {
		slog.InfoContext(ctx, "dispatch RBAC preflight ok",
			"component", "scheduler", "namespace", client.Namespace)
	}
	return func(r *config.Repo) (agent.Dispatcher, error) {
		d, err := k8s.NewJobDispatcher(ctx, client, client.Namespace, r.Name, opts.JobTemplate, binary, r.Config.WorkerImage, r.Config.Devcontainer)
		if err != nil {
			return nil, fmt.Errorf("build dispatcher for loop %s: %w", r.Name, err)
		}
		if opts.StorageBackend == runstore.BackendGRPC {
			// PV-free workers: the branch is always the base branch (the leader
			// resets its clone to base every dispatch; the agent recovers its PR
			// branch in-session), and the credential helper uses the worker-binary
			// path so it resolves inside a devcontainer worker too.
			d.GRPC = &k8s.GRPCWorkerConfig{
				RepoURL:          r.Config.RepoURL,
				HeadBranch:       r.Config.HeadBranch,
				CredentialHelper: workerHelperCmd(binary),
				Endpoint:         opts.RunStoreEndpoint,
				Token:            opts.RunStoreToken,
			}
		}
		return d, nil
	}, nil
}

// tickForever runs a tick on every interval until ctx is cancelled.
func tickForever(ctx context.Context, opts schedulerOpts, factory dispatcherFactory) error {
	// The standalone scheduler command has no Web UI / webhook receiver, so it
	// never accumulates per-issue wake hints — every tick is un-hinted.
	if err := tickOnce(ctx, opts, factory, nil, false, nil); err != nil {
		slog.ErrorContext(ctx, "tick failed", "component", "scheduler", "err", err)
	}
	t := time.NewTicker(opts.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			if err := tickOnce(ctx, opts, factory, nil, false, nil); err != nil {
				slog.ErrorContext(ctx, "tick failed", "component", "scheduler", "err", err)
			}
		}
	}
}

// tickOnce is one scheduling round: run every loop concurrently with its own
// per-loop JobDispatcher. The Lease is the global lock; the on-disk lockfile
// is not used (running it on a shared RWX volume risks "live" PIDs that
// belong to a different Pod's namespace).
//
// hints carries the per-tick wake state accumulated since the last tick, keyed
// by loop name: prioritised issue numbers (issue #448), the affected PR number
// (issue #556), and a LoopOnly bit set by the webhook receiver to say "this
// tick is for me, please skip the other loops". nil means an un-hinted tick
// (the periodic safety net).
//
// loopOnly is true when every entry in hints came from a webhook-style wake
// (i.e. every entry sets LoopOnly). In that case loops not named in hints are
// skipped entirely — a single comment on one repo no longer triggers a full
// pass over the others. false (the default, including the safety-net tick and
// any tick that mixed in a UI / opened-ack wake) keeps the scan-all behaviour.
//
// openedHints carries the freshly-opened issues the webhook layer reported
// since the last tick (#539). The loop runner prepends the agentloop:seen
// acknowledgement on each of these at the start of Run(). nil leaves the
// fast ack disabled — those issues still receive the regular per-tick managed
// blocks once the tick picks them up.
func tickOnce(ctx context.Context, opts schedulerOpts, factory dispatcherFactory, hints map[string]*loopHints, loopOnly bool, openedHints map[string]*loopHints) error {
	sources, err := listRepoSources(ctx, opts)
	if err != nil {
		return err
	}
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for _, src := range sources {
		loopHint := hints[src.name]
		if loopOnly && loopHint == nil {
			// Webhook-only tick for a different loop — skip this one so a
			// delivery for repo A no longer triggers a full per-prompt pass
			// on repos B..E (issue #556). The periodic safety-net tick keeps
			// scanning everything.
			continue
		}
		loopOpened := openedHints[src.name]
		// The repo-routing lane (issue #1047) may offer to move an issue filed
		// in the wrong repo to the matching one. Its candidate destinations are
		// exactly the OTHER configured repos in this instance — computed here,
		// where the full set is in hand — so a move can never target a repo the
		// operator has not configured.
		siblings := siblingRoutingTargets(sources, src.name)
		wg.Add(1)
		go func(src repoSource, loopHint, loopOpened *loopHints, siblings []loop.RepoRoutingTarget) {
			defer wg.Done()
			if err := runLoopFromSource(ctx, src, opts.DataDir, workerHelperCmd(opts.WorkerBinary), factory, opts.Metrics, opts.RateLimits, opts.ForgeAuth, opts.Mirrors, loopHint, loopOpened, siblings); err != nil {
				slog.ErrorContext(ctx, "loop tick failed", "component", "loop", "loop", src.name, "err", err)
				mu.Lock()
				errs = append(errs, fmt.Errorf("loop %s: %w", src.name, err))
				mu.Unlock()
			}
		}(src, loopHint, loopOpened, siblings)
	}
	wg.Wait()
	return errors.Join(errs...)
}

// repoSource points a tick at one repo's config, already loaded from the v2
// config DB. Kept as a thin wrapper so tickOnce's webhook-hint routing and
// error containment can stay indexed by repo name without threading the full
// *config.Repo through every loop.
type repoSource struct {
	name string
	repo *config.Repo
}

// listRepoSources returns the tick's repo set from the v2 config DB. A nil
// ConfigDB is a hard configuration error — the v1 file loader is gone (issue
// #687), so there is no source of truth for the daemon otherwise. A DB with
// zero repos is not an error — the daemon logs it and returns an empty slice
// so a mis-populated deployment is easy to spot in the tick log.
func listRepoSources(ctx context.Context, opts schedulerOpts) ([]repoSource, error) {
	if opts.ConfigDB == nil {
		return nil, fmt.Errorf("scheduler: --config-db is required (the v1 file loader was removed in issue #687)")
	}
	repos, err := opts.ConfigDB.LoadAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("config-db LoadAll: %w", err)
	}
	if len(repos) == 0 {
		slog.InfoContext(ctx, "config-db has no repos; nothing to tick this round", "component", "scheduler")
		return nil, nil
	}
	out := make([]repoSource, len(repos))
	for i, r := range repos {
		out[i] = repoSource{name: r.Name, repo: r}
	}
	return out, nil
}

// ensureGlobalHelperOnce repairs the global git credential helper for host at
// most once per process. It is serialised by globalHelperMu so concurrent ticks
// for repos sharing a host never run overlapping `git config --global` commands
// (which would race on the config file lock). A failure is logged and left
// unmarked so a later tick retries; EnsureGlobalHelper is idempotent.
func ensureGlobalHelperOnce(ctx context.Context, loopName, host string) {
	globalHelperMu.Lock()
	defer globalHelperMu.Unlock()
	if globalHelperDone[host] {
		return
	}
	if err := gitcred.EnsureGlobalHelper(ctx, host, helperCmd()); err != nil {
		slog.ErrorContext(ctx, "repair global credential helper failed", "component", "loop", "loop", loopName, "host", host, "err", err)
		return
	}
	globalHelperDone[host] = true
}

// runLoopFromSource delegates to runLoopForRepo now that every source comes
// from the v2 config DB (src.repo is always populated). Kept as a thin shim
// so tickOnce reads the same before/after the file loader was removed.
func runLoopFromSource(ctx context.Context, src repoSource, dataDir, workerHelper string, factory dispatcherFactory, reg *metrics.Registry, rateLimits *ratelimits.Tracker, forgeAuth *forgetoken.Tracker, mirrors *mirrorRegistry, hints, opened *loopHints, routingTargets []loop.RepoRoutingTarget) error {
	return runLoopForRepo(ctx, src.repo, dataDir, workerHelper, factory, reg, rateLimits, forgeAuth, mirrors, hints, opened, routingTargets)
}

// siblingRoutingTargets returns the repo-routing candidate destinations for
// the loop named self: every OTHER configured repo in sources. This is the
// single point that bounds the repo-routing lane to configured repos — a repo
// the forge token can see but the operator has not configured never appears
// here (issue #1047).
func siblingRoutingTargets(sources []repoSource, self string) []loop.RepoRoutingTarget {
	var out []loop.RepoRoutingTarget
	for _, s := range sources {
		if s.name == self || s.repo == nil || s.repo.Config == nil {
			continue
		}
		out = append(out, loop.RepoRoutingTarget{Name: s.name, RepoURL: s.repo.Config.RepoURL})
	}
	return out
}

// runLoopForRepo is the tick body once a *config.Repo is already in hand.
// The v2 config DB carries the acpx-config as raw YAML text alongside
// config.yaml (issue #687), so the tick parses it in-memory instead of
// re-reading from disk. See k8s/dispatcher.Start for the "acpx-config on
// the shared volume" pattern the worker Pod reads back.
func runLoopForRepo(ctx context.Context, repo *config.Repo, dataDir, workerHelper string, factory dispatcherFactory, reg *metrics.Registry, rateLimits *ratelimits.Tracker, forgeAuth *forgetoken.Tracker, mirrors *mirrorRegistry, hints, opened *loopHints, routingTargets []loop.RepoRoutingTarget) error {
	// Repair the global git credential helper for this loop's forge host so any
	// git invocation that bypasses clone.CredArgs — an ambient fetch on the
	// shared clone cache, or a command the agent runs itself inside the worker
	// (HOME is the same PV) — authenticates via agentloop instead of a stale
	// hand-installed helper.
	if host, _, _, perr := forges.ParseRepoURL(repo.Config.RepoURL); perr == nil {
		ensureGlobalHelperOnce(ctx, repo.Name, host)
	}
	// Skip the whole tick when the loop's forge token is exhausted: every
	// call this Runner would issue (write-access probe, list workflow runs,
	// list open PRs, per-issue CI/auto-merge polls) would just spend the
	// trickle of recovering quota on 403s and keep the budget pinned
	// (issue #554). We let the next periodic tick or webhook wake retry
	// after the advisory reset, and emit one clear log line instead of a
	// wall of repeated 403s.
	if rateLimits != nil {
		if st, ok := rateLimits.ActiveFor(repo.Name, repo.Config.RepoURL, time.Now()); ok {
			slog.WarnContext(ctx, "forge primary rate-limit active; skipping tick",
				"component", "loop", "loop", repo.Name,
				"limited_until", st.LimitedUntil.Format(time.RFC3339), "kind", st.Kind)
			return nil
		}
	}
	if repo.AcpxConfigYAML == "" {
		// A missing acpx-config is a config error, not a transient one: it will
		// fail identically on every tick until an operator edits the repo, so
		// log it once and skip rather than re-spamming the log (and failing the
		// aggregate daemon tick) every --interval (issue #969).
		logConfigErrorOnce(ctx, repo.Name, "acpx-config is missing from the config DB; edit the repo in the Web UI to populate it")
		return nil
	}
	acpxConfig, err := agent.ParseConfig([]byte(repo.AcpxConfigYAML))
	if err != nil {
		logConfigErrorOnce(ctx, repo.Name, fmt.Sprintf("acpx-config in the config DB does not parse: %v", err))
		return nil
	}
	// With a mirror registry (daemon mode) the loop reads through the per-loop
	// mirror-backed CachedClient; otherwise it talks to the forge directly.
	var tr tracker.Tracker
	if mirrors != nil {
		tr, err = mirrors.trackerFor(ctx, repo)
	} else {
		tr, err = tracker.New(ctx, repo.Config.RepoURL,
			tracker.WithLoopName(repo.Name),
			tracker.WithObserver(reg),
		)
	}
	if err != nil {
		// A repo-host mismatch is a config error: the configured repoURL
		// points at a host that does not host this owner/repo (typically
		// a stale mirror — issue #449). Log a one-line diagnostic and skip
		// the tick so the daemon stays up while the operator fixes the
		// configuration; a transient forge outage is bubbled up unchanged.
		if errors.Is(err, tracker.ErrRepoHostMismatch) {
			slog.ErrorContext(ctx, "repoURL is not a live repository on its own host — refusing to start (see issue #449)",
				"component", "loop", "loop", repo.Name, "repo_url", repo.Config.RepoURL, "err", err)
			return nil
		}
		return err
	}
	notifier, err := notify.New(repo.Config.SupervisorNotifyURLs)
	if err != nil {
		return fmt.Errorf("notifier: %w", err)
	}
	dispatcher, err := factory(repo)
	if err != nil {
		return err
	}
	// Webhook delivery is only wired by the daemon (which owns the auto-install
	// path on mirrorRegistry). In scheduler-only mode the loop relies entirely
	// on the periodic safety-net tick; surface that to the runner so it can
	// warn on every input issue (issue #540).
	var (
		webhookOK     bool
		webhookReason string
	)
	if mirrors != nil {
		webhookOK, webhookReason = mirrors.webhookStatusFor(repo.Name)
	} else {
		webhookReason = "scheduler mode does not install webhooks"
	}
	r := &loop.Runner{
		Repo:            repo,
		Acpx:            acpxConfig,
		Tracker:         tr,
		Notifier:        notifier,
		IssuesDir:       filepath.Join(dataDir, repo.Name, "issues"),
		HelperCmd:       helperCmd(),
		WorkerHelperCmd: workerHelper,
		Dispatcher:      dispatcher,
		Metrics:         reg,
		RateLimits:      rateLimits,
		ForgeAuth:       forgeAuth,
		WebhookOK:       webhookOK,
		WebhookReason:   webhookReason,

		RepoRoutingTargets: routingTargets,
	}
	// Repo-triggered jobs (issue #1209) need cluster-Job creation, so wire the
	// hook only for the Kubernetes JobDispatcher; a non-k8s dispatcher leaves
	// it nil and the feature stays inert.
	if jd, ok := dispatcher.(*k8s.JobDispatcher); ok {
		r.DispatchRepoJob = func(ctx context.Context, name string, attempt int, labels map[string]string, podSpec map[string]any, backoffLimit int32, deadlineSecs int64) (string, error) {
			return jd.DispatchRepoJob(ctx, name, attempt, labels, podSpec, backoffLimit, deadlineSecs)
		}
		r.RepoJobPhase = func(ctx context.Context, jobName string) (string, error) {
			p, err := jd.RepoJobPhase(ctx, jobName)
			return string(p), err
		}
	}
	applyHints(r, hints, opened)
	return r.Run(ctx)
}

// applyHints copies the tick's wake hints onto the Runner. Extracted from
// runLoopForRepo so the one place that decides whether a tick is narrowed is
// directly testable — it is otherwise reachable only through a full tick.
func applyHints(r *loop.Runner, hints, opened *loopHints) {
	if hints != nil {
		r.PriorityIssues = hints.Issues
		r.PriorityPRs = hints.PRs
		r.RepoTriggerOnly = hints.RepoTriggerOnly
		r.ChatFinalizeOnly = hints.ChatFinalizeOnly
	}
	if opened == nil {
		return
	}
	r.OpenedIssues = opened.Issues
	// The two hint sets are drained separately and non-atomically, so a
	// freshly-opened issue can land in `opened` while `hints` was drained a
	// moment earlier carrying a push. Narrowing would then consume the ack
	// without acting on it, delaying the reporter's "received" line by a tick.
	// Cheap to avoid: an ack means there is issue work to do.
	if len(opened.Issues) > 0 {
		r.RepoTriggerOnly = false
		r.ChatFinalizeOnly = false
	}
}
