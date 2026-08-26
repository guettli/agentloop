package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"runtime"
	"time"
)

// Sampling rates for the profiles Go does not collect unless asked. Both are
// off by default in the runtime, which is why a freshly exposed /debug/pprof
// serves empty block and mutex profiles and looks broken.
const (
	// One sample per millisecond spent blocked. Fine-grained enough to show
	// which channel or lock a goroutine waits on, coarse enough not to matter.
	blockProfileRateNanos = 1_000_000
	// Sample 1 in 100 mutex contention events.
	mutexProfileFraction = 100
)

// startDebugServer serves net/http/pprof on its own listener, returning once
// the server is accepting; it stops when ctx is cancelled. An empty addr
// disables it, which is the default.
//
// Deliberately NOT mounted on the Web UI's mux. That one is published at
// agentloop.thomas-guettler.de, and /debug/pprof hands out goroutine stacks,
// the process command line (which carries flag values) and heap contents. On a
// separate address, exposure is a deployment decision -- bind it to a private
// interface -- instead of something that silently follows the public UI.
func startDebugServer(ctx context.Context, addr string) error {
	if addr == "" {
		return nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("debug listen %s: %w", addr, err)
	}

	runtime.SetBlockProfileRate(blockProfileRateNanos)
	runtime.SetMutexProfileFraction(mutexProfileFraction)

	// Registered explicitly rather than by importing net/http/pprof for its
	// side effect: that would attach these handlers to http.DefaultServeMux,
	// which is a footgun the moment anything else serves that mux.
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			slog.Error("debug server stopped", "component", "debug", "err", serveErr)
		}
	}()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	slog.InfoContext(ctx, "debug server listening (pprof)",
		"component", "debug", "addr", ln.Addr(),
		"block_profile_rate_ns", blockProfileRateNanos,
		"mutex_profile_fraction", mutexProfileFraction)
	return nil
}
