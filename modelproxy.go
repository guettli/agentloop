package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/guettli/agentloop/internal/modelproxy"
	"github.com/guettli/agentloop/internal/runstore"
)

// modelProxyFlags are the daemon's model proxy settings (#1585). Both empty
// leaves the proxy off; one without the other is an error.
type modelProxyFlags struct {
	addr     string
	upstream string
}

// enabled reports whether the proxy is configured. validate must have passed.
func (f modelProxyFlags) enabled() bool { return f.addr != "" }

// validate fails on a half-set configuration and on a missing API key, so a
// typo cannot leave workers without a model provider.
func (f modelProxyFlags) validate() error {
	if f.addr == "" && f.upstream == "" {
		return nil
	}
	if f.addr == "" || f.upstream == "" {
		return errors.New("--model-proxy-addr and --model-proxy-upstream must be set together")
	}
	if os.Getenv(modelproxy.APIKeyEnv) == "" {
		return fmt.Errorf("--model-proxy-upstream is set but %s is empty: put the provider API key in agentloop-secrets", modelproxy.APIKeyEnv)
	}
	return nil
}

// startModelProxy binds the proxy's listener and serves it in the
// background. Like the RunStore it is not stopped on SIGTERM: in-flight
// workers still need it while the daemon drains them, and it ends with the
// process.
func startModelProxy(f modelProxyFlags, auth runstore.PodAuthenticator) error {
	upstream, err := url.Parse(f.upstream)
	if err != nil {
		return fmt.Errorf("--model-proxy-upstream: %w", err)
	}
	h, err := modelproxy.New(modelproxy.Config{
		Upstream: upstream,
		APIKey:   os.Getenv(modelproxy.APIKeyEnv),
		Auth:     runstore.CachePodAuthenticator(auth),
	})
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", f.addr)
	if err != nil {
		return fmt.Errorf("model proxy listen %s: %w", f.addr, err)
	}
	// No WriteTimeout: a streamed Messages response can run for many minutes.
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("model proxy stopped", "component", "modelproxy", "err", err)
		}
	}()
	slog.Info("model proxy listening", "component", "modelproxy", "addr", f.addr, "upstream", upstream.String())
	return nil
}
