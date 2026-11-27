package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/guettli/agentloop/internal/metrics"
	"github.com/guettli/agentloop/internal/modelproxy"
	"github.com/guettli/agentloop/internal/modelusage"
	"github.com/guettli/agentloop/internal/runstore"
)

// modelProxyFlags are the daemon's model proxy settings (#1585). Both empty
// leaves the proxy off; one without the other is an error.
type modelProxyFlags struct {
	addr      string
	upstream  string
	workerURL string
}

// forAllWorkers reports whether every worker uses the proxy. Then no worker
// needs the leader's subscription credential, so the RunStore refuses to
// hand it out.
func (f modelProxyFlags) forAllWorkers() bool { return f.workerURL != "" }

// enabled reports whether the proxy is configured. validate must have passed.
func (f modelProxyFlags) enabled() bool { return f.addr != "" }

// validate fails on a half-set configuration, a bad upstream URL and a
// missing API key, before the daemon sets anything else up, so a typo cannot
// leave workers without a model provider.
func (f modelProxyFlags) validate() error {
	if f.workerURL != "" && f.addr == "" {
		return errors.New("--model-proxy-worker-url needs --model-proxy-addr")
	}
	if f.workerURL != "" {
		u, err := url.Parse(f.workerURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("--model-proxy-worker-url %q must be an absolute http(s) URL", f.workerURL)
		}
	}
	if f.addr == "" && f.upstream == "" {
		return nil
	}
	if f.addr == "" || f.upstream == "" {
		return errors.New("--model-proxy-addr and --model-proxy-upstream must be set together")
	}
	if _, err := modelproxy.ParseUpstream(f.upstream); err != nil {
		return fmt.Errorf("--model-proxy-upstream: %w", err)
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
func startModelProxy(f modelProxyFlags, auth runstore.PodAuthenticator, onUsage modelproxy.UsageFunc) error {
	h, err := modelproxy.New(modelproxy.Config{
		Upstream: f.upstream,
		APIKey:   os.Getenv(modelproxy.APIKeyEnv),
		Auth:     runstore.CachePodAuthenticator(auth),
		OnUsage:  onUsage,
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
	slog.Info("model proxy listening", "component", "modelproxy", "addr", f.addr, "upstream", f.upstream)
	return nil
}

// modelUsageSink books the usage the proxy measured (#1585 step 4): into the
// per-loop metrics, and into the run's ledger file (runstore.ModelUsageFile),
// which the run database mirrors like the other run files. A Pod dispatched
// before the leader recorded its run (no RunTS) is metered per loop only.
//
// The ledger is written by one background goroutine, so the end of a
// response never waits for file I/O or for another run's update. When the
// queue is full, the request waits for room (it is not dropped: these
// numbers are the base for billing).
func modelUsageSink(dataDir string, store runstore.RunStore, reg *metrics.Registry) modelproxy.UsageFunc {
	putter, ok := store.(modelusage.Putter)
	if !ok {
		slog.Warn("model proxy: the run store cannot write usage ledgers; usage is metered per loop only",
			"component", "modelproxy", "store", fmt.Sprintf("%T", store))
	}
	type entry struct {
		pc runstore.PodCaller
		u  modelusage.Usage
	}
	var queue chan entry
	if ok {
		rec := modelusage.NewRecorder(dataDir, putter)
		queue = make(chan entry, modelUsageQueue)
		go func() {
			for e := range queue {
				ref := runstore.RunRef{Loop: e.pc.Loop, Issue: e.pc.Issue, RunTS: e.pc.RunTS}
				if err := rec.Add(ref, e.u); err != nil {
					slog.Error("model proxy: cannot write the run's usage ledger",
						"component", "modelproxy", "loop", e.pc.Loop, "issue", e.pc.Issue, "run_ts", e.pc.RunTS, "err", err)
				}
			}
		}()
	}
	return func(ctx context.Context, pc runstore.PodCaller, u modelusage.Usage) {
		reg.RecordModelUsage(pc.Loop, u)
		if u.Incomplete {
			slog.InfoContext(ctx, "model proxy: response without its final usage; output tokens may be undercounted",
				"component", "modelproxy", "loop", pc.Loop, "issue", pc.Issue, "pod", pc.Pod, "model", u.Model)
		}
		if queue == nil || pc.RunTS == "" {
			return
		}
		queue <- entry{pc, u}
	}
}

// modelUsageQueue is how many responses' usage may wait for the ledger
// writer.
const modelUsageQueue = 1024
