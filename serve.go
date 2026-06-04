package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/guettli/agentloop/internal/webui"
	"github.com/guettli/agentloop/internal/webui/store"
)

// webuiStoreDirName is the subdirectory of loop-data/ that holds Web UI
// state: approved users, pending registrations, sessions, and in-flight
// challenge data.
const webuiStoreDirName = "webui"

// runServe implements: agentloop serve [flags]
//
// The server is read-only: it never moves labels, never spawns agents. It
// reflects what is on disk so the operator can see what the cron tick is
// doing.
func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	loopDir := fs.String("loop", "loop", "path to the (git-tracked) config directory")
	dataDir := fs.String("loop-data", "", "path to the runtime data directory; default: "+dataDirFlagHelp)
	addr := fs.String("addr", "127.0.0.1:8080", "TCP address to listen on")
	rpID := fs.String("rp-id", "localhost", "WebAuthn Relying Party ID (effective domain, no scheme/port)")
	rpName := fs.String("rp-name", "AgentLoop", "WebAuthn display name shown by the platform passkey UI")
	origins := fs.String("origins", "", "comma-separated list of allowed browser origins (e.g. http://localhost:8080)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("usage: agentloop serve [flags]")
	}

	resolvedData, err := resolveDataDir(*loopDir, *dataDir)
	if err != nil {
		return err
	}

	originList := splitOrigins(*origins)
	if len(originList) == 0 {
		// Default to one origin derived from -addr so the common case
		// (localhost development) needs no extra flags.
		originList = []string{"http://" + *addr}
	}

	s, err := webui.New(webui.Config{
		RPID:          *rpID,
		RPDisplayName: *rpName,
		Origins:       originList,
		Data:          webui.NewData(*loopDir, resolvedData),
		Store:         store.New(filepath.Join(resolvedData, webuiStoreDirName)),
	})
	if err != nil {
		return err
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           s,
		ReadHeaderTimeout: 5 * time.Second,
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	log.Printf("agentloop serve: listening on http://%s (rp-id=%s, origins=%v)",
		ln.Addr(), *rpID, originList)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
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
