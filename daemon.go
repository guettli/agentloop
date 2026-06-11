package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/k8s"
	"github.com/guettli/agentloop/internal/metrics"
	"github.com/guettli/agentloop/internal/webhook"
	"github.com/guettli/agentloop/internal/webui"
	"github.com/guettli/agentloop/internal/webui/store"
)

// newDaemonCmd implements: agentloop daemon [flags]
//
// daemon runs both the read-only Web UI server and the periodic agent loop
// ticks in a single Go process. It is Kubernetes-only: each tick dispatches
// per-issue agents as batch/v1.Jobs via internal/k8s.JobDispatcher.
func newDaemonCmd() *cobra.Command {
	var (
		loopDir, dataDir string
		addr             string
		rpID, rpName     string
		origins          string
		interval         time.Duration
		jobTemplate      string
		workerBinary     string
		webhookBaseURL   string
	)
	cmd := &cobra.Command{
		Use:           "daemon",
		Short:         "Run both the Web UI server and the periodic agent loop",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := k8s.RequireInCluster(); err != nil {
				return fmt.Errorf("daemon: %w", err)
			}
			resolvedData, err := resolveDataDir(loopDir, dataDir)
			if err != nil {
				return err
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
			wake := func(loopName string) {
				log.Printf("daemon: webhook for loop %s; queueing tick", loopName)
				select {
				case tickChan <- struct{}{}:
				default:
					// A tick is already queued; the in-flight one will
					// reconcile any state this webhook reports.
				}
			}

			// One registry per process is shared between the tick worker and
			// the Web UI handler, so /metrics and the dashboard health card
			// observe the same numbers.
			reg := metrics.NewRegistry()

			ctx := cmd.Context()

			// Per-loop forge mirrors live for the daemon's lifetime (PV-backed
			// SQLite + a Reconciler goroutine per loop), fetched per tick by the
			// scheduler and marked dirty by the webhook handler. See issue #329.
			if webhookSecret == "" {
				log.Printf("daemon: AGENTLOOP_WEBHOOK_SECRET unset; webhook auto-install disabled (deliveries will 401)")
			}
			mirrors := newMirrorRegistry(ctx, resolvedData, reg, webhookBaseURL, webhookSecret)
			defer mirrors.Close()

			// Hourly lost-hint backstop: re-list each loop's watched labels so a
			// dropped webhook (notably discovery of newly-labelled work)
			// self-corrects within the hour instead of waiting for a restart.
			go mirrors.RunResyncLoop(ctx)

			// markDirty turns a verified webhook into mirror cache-invalidation
			// hints: it resolves the affected resource key(s) and marks them
			// dirty so the loop's Reconciler re-fetches them. No-op until the
			// loop's mirror has been opened (first tick).
			markDirty := func(loopName string, ev webhook.Event, body []byte) {
				m := mirrors.mirrorFor(loopName)
				if m == nil {
					return
				}
				for _, key := range webhook.ResourceKeys(ev, body, m.ResolvePR) {
					if err := m.MarkDirty(key); err != nil {
						log.Printf("daemon: mark dirty %s for loop %s: %v", key, loopName, err)
					}
				}
			}

			s, err := webui.New(webui.Config{
				RPID:                 rpID,
				RPDisplayName:        rpName,
				Origins:              originList,
				Data:                 webui.NewData(loopDir, resolvedData),
				Store:                store.New(filepath.Join(resolvedData, webuiStoreDirName)),
				OnWebhook:            wake,
				OnWebhookDirty:       markDirty,
				DefaultWebhookSecret: webhookSecret,
				Metrics:              reg,
			})
			if err != nil {
				return err
			}

			srv := &http.Server{
				Addr:              addr,
				Handler:           s,
				ReadHeaderTimeout: 5 * time.Second,
			}
			ln, err := net.Listen("tcp", addr)
			if err != nil {
				return err
			}
			log.Printf("agentloop daemon: web UI listening on http://%s (rp-id=%s, origins=%v)",
				ln.Addr(), rpID, originList)

			errCh := make(chan error, 1)
			go func() { errCh <- srv.Serve(ln) }()

			// Drive the SSE /api/v1/events stream: poll the data layer and
			// publish change events so subscribed clients see updates without
			// re-polling (closes #138 once the SPA wires the EventSource).
			go s.RunEventPoller(ctx)

			// Ticker for periodic ticks. With forge webhooks waking the loop
			// on relevant events, the periodic tick is the long-interval
			// safety net (covers cooldown expiry, idle-alert window, missed
			// webhook deliveries and CI states from providers that do not
			// deliver checks).
			ticker := time.NewTicker(interval)
			defer ticker.Stop()

			// The loop dir is populated asynchronously by the git-sync sidecar
			// into a shared emptyDir, so on a fresh pod the very first tick can
			// race the clone and find zero loops — leaving ColdSync and webhook
			// auto-install to slip to the next periodic tick (#389). Bound the
			// wait so a genuinely empty/misconfigured loop dir still proceeds;
			// the periodic ticker recovers if git-sync is slower than expected.
			if !waitForLoopDirPopulated(ctx, loopDir, firstTickLoopDirTimeout) {
				log.Printf("daemon: loop dir %q still empty after %s; firing first tick anyway", loopDir, firstTickLoopDirTimeout)
			}

			// Trigger the first tick immediately
			tickChan <- struct{}{}

			// Periodic tick scheduler
			go func() {
				for {
					select {
					case <-ctx.Done():
						return
					case <-ticker.C:
						select {
						case tickChan <- struct{}{}:
						default:
							// Previous tick is still running, skip this one
						}
					}
				}
			}()

			client, err := k8s.NewInClusterClient()
			if err != nil {
				return fmt.Errorf("daemon: %w", err)
			}
			schedOpts := schedulerOpts{
				LoopDir:      loopDir,
				DataDir:      resolvedData,
				Interval:     interval,
				JobTemplate:  jobTemplate,
				WorkerBinary: workerBinary,
				Metrics:      reg,
				Mirrors:      mirrors,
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
						log.Printf("daemon: starting agent loop tick")
						if err := tickOnce(ctx, schedOpts, factory); err != nil {
							log.Printf("daemon: agent loop tick error: %v", err)
						} else {
							log.Printf("daemon: agent loop tick completed successfully")
						}
					}
				}
			}()

			select {
			case <-ctx.Done():
				log.Printf("daemon: shutting down web server...")
				shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				return srv.Shutdown(shutdownCtx)
			case err := <-errCh:
				if errors.Is(err, http.ErrServerClosed) {
					return nil
				}
				return err
			}
		},
	}
	cmd.Flags().StringVar(&loopDir, "loop-dir", "loop", "path to the (git-tracked) config directory")
	cmd.Flags().StringVar(&dataDir, "loop-data", "", "path to the runtime data directory; default: "+dataDirFlagHelp)
	cmd.Flags().StringVar(&addr, "addr", "127.0.0.1:8080", "TCP address to listen on")
	cmd.Flags().StringVar(&rpID, "rp-id", "localhost", "WebAuthn Relying Party ID (effective domain, no scheme/port)")
	cmd.Flags().StringVar(&rpName, "rp-name", "AgentLoop", "WebAuthn display name shown by the platform passkey UI")
	cmd.Flags().StringVar(&origins, "origins", "", "comma-separated list of allowed browser origins (e.g. http://localhost:8080)")
	cmd.Flags().DurationVar(&interval, "interval", time.Hour, "safety-net interval between scheduled agent loop ticks (webhooks wake the loop in between)")
	cmd.Flags().StringVar(&jobTemplate, "job-template", defaultJobTemplateConfigMap, "ConfigMap name holding the worker PodSpec template")
	cmd.Flags().StringVar(&workerBinary, "worker-binary", "", "path the worker Pod runs agentloop from; empty uses the leader's own path. Set to the inject-agentloop target (e.g. /agentloop-bin/agentloop) to use the injected binary regardless of worker image")
	cmd.Flags().StringVar(&webhookBaseURL, "webhook-base-url", "", "public base URL the forge delivers webhooks to (e.g. https://agentloop.example.com); empty uses the first --origins entry. Hooks are auto-installed at <base>/webhooks/<loop> when AGENTLOOP_WEBHOOK_SECRET is set")
	return cmd
}

// firstTickLoopDirTimeout bounds how long the daemon waits for git-sync to
// populate the shared loop dir before the very first tick. Sized to comfortably
// cover a cold-cache clone of a small config repo; if it elapses the daemon
// ticks anyway and the periodic ticker keeps trying.
const firstTickLoopDirTimeout = 60 * time.Second

// firstTickLoopDirPollInterval is the gap between glob checks while waiting
// for git-sync. Short enough that a healthy startup is unblocked within a
// second of the clone completing.
const firstTickLoopDirPollInterval = time.Second

// waitForLoopDirPopulated polls loopDir until at least one loop config.yaml
// appears or timeout elapses, honoring ctx. Returns true if a config was seen,
// false on timeout or context cancellation. Used to keep the first daemon
// tick from racing the git-sync sidecar's clone (#389).
func waitForLoopDirPopulated(ctx context.Context, loopDir string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		matches, _ := filepath.Glob(filepath.Join(loopDir, "*", "config.yaml"))
		if len(matches) > 0 {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(firstTickLoopDirPollInterval):
		}
	}
}
