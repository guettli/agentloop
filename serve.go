package main

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/metrics"
	"github.com/guettli/agentloop/internal/webui"
	"github.com/guettli/agentloop/internal/webui/spa"
	"github.com/guettli/agentloop/internal/webui/store"
)

// resolveSPA returns the embedded single-page app to serve, or nil when no
// bundle is embedded (e.g. a developer `go build` without first running the
// Vite build). The SPA is always served when present; the original
// AGENTLOOP_SPA=on soak gate from issue #448 was removed in issue #477.
func resolveSPA(role string) fs.FS {
	if !spa.HasIndex() {
		log.Printf("%s: no SPA bundle is embedded; / stays unrouted (run `task build:spa` to rebuild)", role)
		return nil
	}
	log.Printf("%s: serving embedded Web UI at /", role)
	return spa.FS()
}

// webuiStoreDirName is the subdirectory of loop-data/ that holds Web UI
// state: approved users, pending registrations, sessions, and in-flight
// challenge data.
const webuiStoreDirName = "webui"

// newServeCmd implements: agentloop serve [flags]
//
// The server is read-only: it never moves labels, never spawns agents. It
// reflects what is on disk so the operator can see what the scheduler is
// doing.
func newServeCmd() *cobra.Command {
	var (
		loopDir, dataDir string
		configDB         string
		addr             string
		rpID, rpName     string
		origins          string
	)
	cmd := &cobra.Command{
		Use:           "serve",
		Short:         "Run the read-only Web UI",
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
				// Default to one origin derived from --addr so the common case
				// (localhost development) needs no extra flags.
				originList = []string{"http://" + addr}
			}

			// CI viewer backend. `serve` renders the same /ci/... routes as
			// the daemon, so it too depends on the otelhouse ClickHouse infra
			// (issue #646: no fallback). CLICKHOUSE_DSN is mandatory.
			otelStore, err := openOTelStore(cmd.Context(), os.Getenv("CLICKHOUSE_DSN"))
			if err != nil {
				return err
			}
			defer func() { _ = otelStore.Close() }()

			// v2 config-in-DB edit surface (issue #684): mirror the daemon by
			// opening --config-db when set so the read-only Web UI can also
			// serve the /api/v1/repos edit endpoints from a developer laptop.
			var repoStore *configdb.Store
			if configDB != "" {
				repoStore, err = configdb.Open(configDB)
				if err != nil {
					return err
				}
				defer func() { _ = repoStore.Close() }()
			}

			// `serve` does not run any ticks, so the registry stays empty —
			// but wiring it lets /metrics still serve build_info and a
			// well-formed (empty) body so a scraper does not 503 on a
			// read-only deployment.
			s, err := webui.New(webui.Config{
				RPID:          rpID,
				RPDisplayName: rpName,
				Origins:       originList,
				Data:          webui.NewData(loopDir, resolvedData),
				Store:         store.New(filepath.Join(resolvedData, webuiStoreDirName)),
				Metrics:       metrics.NewRegistry(),
				OTelStore:     otelStore,
				SPA:           resolveSPA("serve"),
				ConfigDB:      repoStore,
			})
			if err != nil {
				return err
			}

			ln, err := net.Listen("tcp", addr)
			if err != nil {
				return err
			}
			log.Printf("agentloop serve: listening on http://%s (rp-id=%s, origins=%v)",
				ln.Addr(), rpID, originList)
			return runWebUI(cmd.Context(), ln, s)
		},
	}
	cmd.Flags().StringVar(&loopDir, "loop-dir", "loop", "path to the (git-tracked) config directory")
	cmd.Flags().StringVar(&dataDir, "loop-data", "", "path to the runtime data directory; default: "+dataDirFlagHelp)
	cmd.Flags().StringVar(&configDB, "config-db", "", "path to the v2 config SQLite database; when set, /api/v1/repos serves editable repo config")
	cmd.Flags().StringVar(&addr, "addr", "127.0.0.1:8080", "TCP address to listen on")
	cmd.Flags().StringVar(&rpID, "rp-id", "localhost", "WebAuthn Relying Party ID (effective domain, no scheme/port)")
	cmd.Flags().StringVar(&rpName, "rp-name", "AgentLoop", "WebAuthn display name shown by the platform passkey UI")
	cmd.Flags().StringVar(&origins, "origins", "", "comma-separated list of allowed browser origins (e.g. http://localhost:8080)")
	return cmd
}

// runWebUI serves the Web UI handler on ln until ctx is cancelled, driving
// the SSE /api/v1/events Poller in a background goroutine. Shared by `serve`
// and `daemon`; the daemon's extra goroutines (tick scheduler/worker, mirror
// setup) live in daemon.go.
func runWebUI(ctx context.Context, ln net.Listener, s *webui.Server) error {
	srv := &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 5 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	// Drive the SSE /api/v1/events stream: poll the data layer and
	// publish change events so subscribed clients see updates without
	// re-polling (closes #138 once the SPA wires the EventSource).
	go s.RunEventPoller(ctx)
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func splitOrigins(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
