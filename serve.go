package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/forgeusage"
	"github.com/guettli/agentloop/internal/metrics"
	"github.com/guettli/agentloop/internal/webui"

	"github.com/guettli/agentloop/internal/webui/spa"
	"github.com/guettli/agentloop/internal/webui/store"
	"github.com/guettli/otelhouseview/otelstore"
)

// resolveSPA returns the embedded single-page app to serve, or nil when no
// bundle is embedded (e.g. a developer `go build` without first running the
// Vite build). The SPA is always served when present; the original
// AGENTLOOP_SPA=on soak gate from issue #448 was removed in issue #477.
func resolveSPA(role string) fs.FS {
	if !spa.HasIndex() {
		slog.Warn("no SPA bundle is embedded; / stays unrouted (run `task build:spa` to rebuild)", "component", role)
		return nil
	}
	slog.Info("serving embedded Web UI at /", "component", role)
	return spa.FS()
}

// webuiStoreDirName is the subdirectory of repo-data/ that holds Web UI
// state: approved users, pending registrations, sessions, and in-flight
// challenge data.
const webuiStoreDirName = "webui"

// newServeCmd implements: agentloop serve [flags]
//
// The server is read-only: it never moves labels, never spawns agents. It
// reflects the state recorded in the config DB and repo-data/ so the
// operator can see what the scheduler is doing.
func newServeCmd() *cobra.Command {
	var (
		dataDir      string
		configDB     string
		addr         string
		rpID, rpName string
		origins      string
		debugAddr    string
	)
	cmd := &cobra.Command{
		Use:           "serve",
		Short:         "Run the read-only Web UI",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := startDebugServer(cmd.Context(), debugAddr); err != nil {
				return fmt.Errorf("serve: %w", err)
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

			originList := splitOrigins(origins)
			if len(originList) == 0 {
				// Default to one origin derived from --addr so the common case
				// (localhost development) needs no extra flags.
				originList = []string{"http://" + addr}
			}

			// CI viewer backend. ClickHouse is a soft dependency (issue #1036):
			// if unreachable or unset at startup, serve logs a warning and starts
			// with OTel / query workbench surfaces returning 503.
			var otelStore *otelstore.ClickHouseStore
			if dsn := os.Getenv("CLICKHOUSE_DSN"); dsn != "" {
				s, err := openOTelStore(cmd.Context(), dsn)
				if err != nil {
					slog.WarnContext(cmd.Context(), "ClickHouse unreachable at startup; CI trace viewer disabled (503)", "component", "serve", "err", err)
				} else {
					otelStore = s
					defer func() { _ = otelStore.Close() }()
				}
			} else {
				slog.WarnContext(cmd.Context(), "CLICKHOUSE_DSN unset; CI trace viewer disabled (503)", "component", "serve")
			}

			// Forge API usage panel reads agentloop's counter from
			// VictoriaMetrics (issue #645), where its OTLP metrics are
			// remote-written; ClickHouse keeps only logs and traces now. Unset
			// URL -> nil -> the panel 503s.
			var forgeUsage forgeusage.Store
			if vmURL := os.Getenv("VICTORIAMETRICS_URL"); vmURL != "" {
				forgeUsage = forgeusage.OpenVictoriaMetrics(vmURL)
			}

			// The query workbench reads through the same DSN (see openExplore).
			var exploreHandler http.Handler
			if dsn := os.Getenv("CLICKHOUSE_DSN"); dsn != "" {
				explorer, err := openExplore(cmd.Context(), dsn, resolvedData)
				if err != nil {
					slog.WarnContext(cmd.Context(), "open explore workbench failed; query workbench disabled", "component", "serve", "err", err)
				} else {
					exploreHandler = explorer.Handler()
					defer func() { _ = explorer.Close() }()
				}
			}

			// v2 config-in-DB (issue #687): the config DB is the sole source
			// of truth. `serve` opens it read/write so the /api/v1/repos edit
			// endpoints work on a developer laptop the same way they do
			// inside the cluster.
			repoStore, err := configdb.Open(dbPath)
			if err != nil {
				return fmt.Errorf("serve: open --config-db %q: %w", dbPath, err)
			}
			defer func() { _ = repoStore.Close() }()
			if err := reseedBuiltinPrompts(cmd.Context(), repoStore, "serve"); err != nil {
				return fmt.Errorf("serve: reseed built-in prompts: %w", err)
			}

			// `serve` does not run any ticks, so the registry stays empty —
			// but wiring it lets /metrics still serve build_info and a
			// well-formed (empty) body so a scraper does not 503 on a
			// read-only deployment.
			reg := metrics.NewRegistry()
			// Detached from cmd.Context() for the same reason as in daemon.go:
			// it is already cancelled by the time this runs on SIGTERM.
			defer func() { _ = reg.Shutdown(context.WithoutCancel(cmd.Context())) }()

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
				return fmt.Errorf("serve: %w", err)
			}
			go runWebUICleanup(cmd.Context(), webuiStore)
			if err := webuiStore.ValidateBootstrapTokens(); err != nil {
				return fmt.Errorf("bootstrap tokens: %w", err)
			}

			s, err := webui.New(webui.Config{
				RPID:          rpID,
				RPDisplayName: rpName,
				Origins:       originList,
				Data:          webui.NewData(repoStore, resolvedData),
				// Same environment-declared tokens as the daemon (issue #1386):
				// `serve` exposes the same /api/v1 auth path, so a token that
				// works against one must work against the other — an
				// inconsistency here would surface as an unexplained 401.
				Store:      webuiStore,
				Metrics:    reg,
				OTelStore:  otelStore,
				ForgeUsage: forgeUsage,
				SPA:        resolveSPA("serve"),
				Docs:       resolveDocs("serve"),
				Explore:    exploreHandler,
				ConfigDB:   repoStore,
			})
			if err != nil {
				return err
			}

			ln, err := net.Listen("tcp", addr)
			if err != nil {
				return err
			}
			slog.InfoContext(cmd.Context(), "web UI listening",
				"component", "serve", "addr", ln.Addr(), "rp_id", rpID, "origins", originList)
			return runWebUI(cmd.Context(), ln, s)
		},
	}
	cmd.Flags().StringVar(&dataDir, "repo-data", "", "path to the runtime data directory; default: "+dataDirFlagHelp)
	cmd.Flags().StringVar(&configDB, "config-db", "", "path to the v2 config SQLite database (source of truth for the repo set); default: "+configDBFlagHelp)
	cmd.Flags().StringVar(&addr, "addr", "127.0.0.1:8080", "TCP address to listen on")
	registerPasskeyFlags(cmd, &rpID, &rpName)
	cmd.Flags().StringVar(&origins, "origins", "", "comma-separated list of allowed browser origins (e.g. http://localhost:8080)")
	cmd.Flags().StringVar(&debugAddr, "debug-addr", "", "TCP address to serve net/http/pprof on (e.g. 127.0.0.1:6060); empty disables it. Never bind this to a public interface -- pprof exposes stacks, the command line and heap contents")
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
	// Populate the dashboard cache before accepting any request so the very
	// first /api/v1/dashboard load is served from the snapshot instead of
	// paying a cold full-disk scan in the unordered startup window (issue
	// #1017). RunEventPoller below reuses this warmed Poller.
	s.WarmDashboard()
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
