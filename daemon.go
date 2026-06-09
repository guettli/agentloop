package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/k8s"
	"github.com/guettli/agentloop/internal/webui"
	"github.com/guettli/agentloop/internal/webui/store"
)

// newDaemonCmd implements: agentloop daemon [flags]
//
// daemon runs both the read-only Web UI server and the periodic agent loop
// ticks in a single Go process.
func newDaemonCmd() *cobra.Command {
	var (
		loopDir, dataDir string
		addr             string
		rpID, rpName     string
		origins          string
		interval         time.Duration
		jobTemplate      string
		workerBinary     string
		preflightFlag    string
	)
	cmd := &cobra.Command{
		Use:           "daemon",
		Short:         "Run both the Web UI server and the periodic agent loop",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			resolvedData, err := resolveDataDir(loopDir, dataDir)
			if err != nil {
				return err
			}

			originList := splitOrigins(origins)
			if len(originList) == 0 {
				originList = []string{"http://" + addr}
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

			s, err := webui.New(webui.Config{
				RPID:          rpID,
				RPDisplayName: rpName,
				Origins:       originList,
				Data:          webui.NewData(loopDir, resolvedData),
				Store:         store.New(filepath.Join(resolvedData, webuiStoreDirName)),
				OnWebhook:     wake,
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

			ctx := cmd.Context()
			errCh := make(chan error, 1)
			go func() { errCh <- srv.Serve(ln) }()

			// Ticker for periodic ticks. With forge webhooks waking the loop
			// on relevant events, the periodic tick is the long-interval
			// safety net (covers cooldown expiry, idle-alert window, missed
			// webhook deliveries and CI states from providers that do not
			// deliver checks).
			ticker := time.NewTicker(interval)
			defer ticker.Stop()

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

			var factory dispatcherFactory
			if k8s.InCluster() {
				client, err := k8s.NewInClusterClient()
				if err != nil {
					return fmt.Errorf("daemon: %w", err)
				}
				mode, err := preflightModeFromFlag(preflightFlag)
				if err != nil {
					return err
				}
				if err := runStartupPreflight(ctx, schedulerOpts{
					LoopDir:      loopDir,
					DataDir:      resolvedData,
					JobTemplate:  jobTemplate,
					WorkerBinary: workerBinary,
				}, mode, preflightDefaultErrWriter()); err != nil {
					return fmt.Errorf("daemon: %w", err)
				}
				factory, err = schedulerDispatcherFactory(ctx, client, schedulerOpts{
					LoopDir:      loopDir,
					DataDir:      resolvedData,
					Interval:     interval,
					JobTemplate:  jobTemplate,
					WorkerBinary: workerBinary,
				})
				if err != nil {
					return err
				}
			}

			// Tick worker
			go func() {
				for {
					select {
					case <-ctx.Done():
						return
					case <-tickChan:
						log.Printf("daemon: starting agent loop tick")
						var err error
						if k8s.InCluster() {
							err = tickOnce(ctx, schedulerOpts{
								LoopDir:      loopDir,
								DataDir:      resolvedData,
								Interval:     interval,
								JobTemplate:  jobTemplate,
								WorkerBinary: workerBinary,
							}, factory)
						} else {
							err = runAll(ctx, loopDir, resolvedData)
						}
						if err != nil {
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
	cmd.Flags().StringVar(&jobTemplate, "job-template", defaultJobTemplateConfigMap, "ConfigMap name holding the worker PodSpec template (in-cluster only)")
	cmd.Flags().StringVar(&workerBinary, "worker-binary", "", "path the worker Pod runs agentloop from; empty uses the leader's own path. Set to the inject-agentloop target (e.g. /agentloop-bin/agentloop) to use the injected binary regardless of worker image")
	cmd.Flags().StringVar(&preflightFlag, "preflight", string(preflightModeFail), "how to react to worker-template preflight findings at startup: fail | warn | off")
	return cmd
}
