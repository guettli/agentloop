package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/k8s"
	"github.com/guettli/agentloop/internal/loop"
	"github.com/guettli/agentloop/internal/notify"
	"github.com/guettli/agentloop/internal/tracker"
)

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

// newSchedulerCmd is the K8s-aware long-running entrypoint. It replaces the
// shell `while true; do agentloop; sleep 300; done` wrapper:
//
//   - Inside a Kubernetes Pod (KUBERNETES_SERVICE_HOST set) it joins a Lease-
//     based leader election with its peers, and only the leader actually runs
//     ticks. Each tick dispatches per-issue agents as batch/v1.Jobs, so the
//     agent process lives in a worker Pod instead of the leader's process
//     tree.
//   - Outside Kubernetes it simply ticks every --interval forever using the
//     local dispatcher (today's detached-subprocess model). This means the
//     same binary can replace the shell loop on plain Linux hosts too.
//
// On SIGTERM or loss of leadership the scheduler stops scheduling new ticks
// but does not interrupt an in-flight tick — that matches the cron model
// (each tick is short and may be aborted at the next signal-check).
func newSchedulerCmd() *cobra.Command {
	var (
		loopDir, dataDir string
		interval         time.Duration
		leaseName        string
		jobTemplate      string
		workerBinary     string
		preflightFlag    string
	)
	cmd := &cobra.Command{
		Use:           "scheduler",
		Short:         "Run agentloop as a long-lived scheduler (Kubernetes-aware leader election)",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			resolvedData, err := resolveDataDir(loopDir, dataDir)
			if err != nil {
				return err
			}
			mode, err := preflightModeFromFlag(preflightFlag)
			if err != nil {
				return err
			}
			return runScheduler(cmd.Context(), schedulerOpts{
				LoopDir:       loopDir,
				DataDir:       resolvedData,
				Interval:      interval,
				LeaseName:     leaseName,
				JobTemplate:   jobTemplate,
				WorkerBinary:  workerBinary,
				PreflightMode: mode,
			})
		},
	}
	cmd.Flags().StringVar(&loopDir, "loop", "loop", "path to the (git-tracked) config directory")
	cmd.Flags().StringVar(&dataDir, "loop-data", "", "path to the runtime data directory (clones, metadata); default: "+dataDirFlagHelp)
	cmd.Flags().DurationVar(&interval, "interval", defaultSchedulerInterval, "safety-net interval between scheduled ticks (forge webhooks wake the daemon in between)")
	cmd.Flags().StringVar(&leaseName, "lease-name", defaultLeaseName, "Kubernetes Lease object name used for leader election (in-cluster only)")
	cmd.Flags().StringVar(&jobTemplate, "job-template", defaultJobTemplateConfigMap, "ConfigMap name holding the worker PodSpec template (in-cluster only)")
	cmd.Flags().StringVar(&workerBinary, "worker-binary", "", "path the worker Pod runs agentloop from; empty uses the leader's own path. Set to the inject-agentloop target (e.g. /agentloop-bin/agentloop) to use the injected binary regardless of worker image")
	cmd.Flags().StringVar(&preflightFlag, "preflight", string(preflightModeFail), "how to react to worker-template preflight findings at startup: fail | warn | off")
	return cmd
}

// schedulerOpts groups the scheduler's plumbing for testability.
type schedulerOpts struct {
	LoopDir     string
	DataDir     string
	Interval    time.Duration
	LeaseName   string
	JobTemplate string

	// WorkerBinary is the path the worker Pod runs as argv[0] (agentloop
	// run-issue …). Empty falls back to the leader's own os.Executable() path,
	// which only works when the worker image carries the binary at the same
	// path. Set it to the path the inject-agentloop init-container writes (e.g.
	// /agentloop-bin/agentloop) so the injected binary is used regardless of the
	// worker image — the whole point of injecting it.
	WorkerBinary string

	// PreflightMode controls the startup self-check that validates worker Job
	// templates against the live cluster. "fail" (default) aborts startup on
	// any failing check; "warn" logs the report but starts anyway; "off"
	// skips the check entirely. See preflight.go and issue #215.
	PreflightMode preflightMode
}

// runScheduler is the scheduler's body, split out so tests can drive it
// directly without a cobra command.
func runScheduler(ctx context.Context, opts schedulerOpts) error {
	if !k8s.InCluster() {
		log.Printf("scheduler: running outside Kubernetes (KUBERNETES_SERVICE_HOST unset); ticking every %s", opts.Interval)
		return tickForever(ctx, opts, nil)
	}
	client, err := k8s.NewInClusterClient()
	if err != nil {
		return fmt.Errorf("scheduler: %w", err)
	}
	identity := podIdentity()
	log.Printf("scheduler: joining leader election as %q in namespace %q", identity, client.Namespace)

	if err := runStartupPreflight(ctx, opts, opts.PreflightMode, preflightDefaultErrWriter()); err != nil {
		return fmt.Errorf("scheduler: %w", err)
	}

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
				log.Printf("scheduler: became leader; starting tick loop at interval %s", opts.Interval)
				if err := tickForever(leaderCtx, opts, dispatcherFactory); err != nil &&
					!errors.Is(err, context.Canceled) {
					log.Printf("scheduler: tick loop: %v", err)
				}
			},
			OnStoppedLeading: func() {
				log.Printf("scheduler: lost leadership; the next acquirer will take over")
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
// when it's missing so the scheduler still has a stable identity on plain
// Linux (where this function is reached only by tests).
func podIdentity() string {
	if name := os.Getenv("POD_NAME"); name != "" {
		return name
	}
	if host, err := os.Hostname(); err == nil {
		return host
	}
	return fmt.Sprintf("pid-%d", os.Getpid())
}

// dispatcherFactory builds one agent.Dispatcher per loop. Outside K8s the
// factory is nil and the loop uses the default LocalDispatcher; inside K8s
// each loop gets its own JobDispatcher (because the dispatcher carries the
// loop name in its Job-naming).
type dispatcherFactory func(l *config.Loop) agent.Dispatcher

// schedulerDispatcherFactory builds a factory that yields a fresh
// JobDispatcher per loop, configured against the operator's worker template.
// Returns nil + nil error when the operator has not provided a worker
// template (the scheduler then falls back to the local dispatcher; useful
// for the "K8s but single-Pod" mode where the operator wants the leader Pod
// itself to spawn agents).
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
	// Probe the ConfigMap once at startup: a fail-fast missing-template
	// error here is much easier to diagnose than a per-loop start failure.
	var cm struct {
		Data map[string]string `json:"data"`
	}
	path := fmt.Sprintf("/api/v1/namespaces/%s/configmaps/%s", client.Namespace, opts.JobTemplate)
	if err := client.Get(ctx, path, &cm); err != nil {
		if k8s.IsNotFound(err) {
			log.Printf("scheduler: no Job template ConfigMap %q in namespace %q; falling back to local dispatcher",
				opts.JobTemplate, client.Namespace)
			return nil, nil
		}
		return nil, fmt.Errorf("scheduler: probe job template: %w", err)
	}
	if _, ok := cm.Data["pod-spec.json"]; !ok {
		return nil, fmt.Errorf("scheduler: job template %q has no pod-spec.json key", opts.JobTemplate)
	}
	return func(l *config.Loop) agent.Dispatcher {
		d, err := k8s.NewJobDispatcher(ctx, client, client.Namespace, l.Name, opts.JobTemplate, binary, l.Config.WorkerImage, l.Config.Devcontainer)
		if err != nil {
			log.Printf("scheduler: build dispatcher for loop %s: %v", l.Name, err)
			return agent.LocalDispatcher{}
		}
		return d
	}, nil
}

// tickForever runs runAll on every interval until ctx is cancelled. The
// factory parameter is the per-loop dispatcher factory; nil means "use the
// default local dispatcher".
func tickForever(ctx context.Context, opts schedulerOpts, factory dispatcherFactory) error {
	if err := tickOnce(ctx, opts, factory); err != nil {
		log.Printf("scheduler: tick: %v", err)
	}
	t := time.NewTicker(opts.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			if err := tickOnce(ctx, opts, factory); err != nil {
				log.Printf("scheduler: tick: %v", err)
			}
		}
	}
}

// tickOnce is one scheduling round: run every loop concurrently, the same
// way the existing cron/single-shot path does, but wiring in the per-loop
// dispatcher when the scheduler is running under leader election.
func tickOnce(ctx context.Context, opts schedulerOpts, factory dispatcherFactory) error {
	if !k8s.InCluster() {
		// Outside K8s the scheduler uses the existing single-shot path so
		// the global lock still serialises overlapping ticks (a long tick
		// won't be re-triggered by a faster ticker).
		return runAll(ctx, opts.LoopDir, opts.DataDir)
	}
	// Inside K8s the Lease is the global lock; the on-disk lockfile is
	// skipped (running it on a shared RWX volume risks "live" PIDs that
	// belong to a different Pod's namespace).
	configs, err := filepath.Glob(filepath.Join(opts.LoopDir, "*", "config.yaml"))
	if err != nil {
		return err
	}
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for _, cfgPath := range configs {
		configDir := filepath.Dir(cfgPath)
		wg.Add(1)
		go func(configDir string) {
			defer wg.Done()
			if err := runLoopWithDispatcher(ctx, configDir, opts.DataDir, factory); err != nil {
				name := filepath.Base(configDir)
				log.Printf("loop %s: %v", name, err)
				mu.Lock()
				errs = append(errs, fmt.Errorf("loop %s: %w", name, err))
				mu.Unlock()
			}
		}(configDir)
	}
	wg.Wait()
	return errors.Join(errs...)
}

// runLoopWithDispatcher mirrors runLoop but wires in the supplied per-loop
// dispatcher (nil falls back to the default local dispatcher).
func runLoopWithDispatcher(ctx context.Context, configDir, dataDir string, factory dispatcherFactory) error {
	l, err := config.LoadLoop(configDir)
	if err != nil {
		return err
	}
	acpxCfg, err := agent.LoadConfig(filepath.Join(configDir, "acpx-config"))
	if err != nil {
		return err
	}
	tr, err := tracker.New(ctx, l.Config.RepoURL)
	if err != nil {
		return err
	}
	notifier, err := notify.New(l.Config.SupervisorNotifyURLs)
	if err != nil {
		return fmt.Errorf("notifier: %w", err)
	}
	r := &loop.Runner{
		Loop:      l,
		Acpx:      acpxCfg,
		Tracker:   tr,
		Notifier:  notifier,
		IssuesDir: filepath.Join(dataDir, l.Name, "issues"),
		HelperCmd: helperCmd(),
	}
	if factory != nil {
		r.Dispatcher = factory(l)
	}
	return r.Run(ctx)
}
