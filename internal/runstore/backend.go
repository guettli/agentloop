package runstore

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/guettli/agentloop/internal/runstore/runstorepb"
)

// unaryParkThreshold flags a runstore unary call that blocked far longer than a
// healthy in-cluster RPC. That is the visible symptom of WaitForReady parking a
// call on a channel recovering from a runstore restart (#1228 root cause A):
// steady-state calls are sub-millisecond, so a multi-second one means the call
// rode out a disruption instead of fast-failing. Logged (not fatal) so the
// otherwise-invisible resilience is observable — count these in the OTLP logs
// the same way #1228's poison-pill errors were counted.
const unaryParkThreshold = 2 * time.Second

// logParkedUnaryCall times each unary runstore RPC and logs the ones that parked
// past unaryParkThreshold, so a rollout landing on an in-flight worker leaves a
// trace. Stateless: no goroutine, negligible overhead on the fast path.
func logParkedUnaryCall(ctx context.Context, method string, req, reply any,
	cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	start := time.Now()
	err := invoker(ctx, method, req, reply, cc, opts...)
	if elapsed := time.Since(start); elapsed >= unaryParkThreshold {
		slog.WarnContext(ctx, "runstore call parked while the channel recovered",
			"method", method, "elapsed_ms", elapsed.Milliseconds(), "err", err)
	}
	return err
}

// maxMsgBytes bounds a single unary gRPC message (prompt / acpx-config /
// output.json read whole). Snapshots stream in chunks and are not bounded by
// this. 64 MiB comfortably covers a long acpx output.json.
const maxMsgBytes = 64 << 20

// Config carries the connection parameters the RunStore client needs.
type Config struct {
	// Endpoint is the leader's RunStore gRPC address (host:port).
	Endpoint string
	// Token is a static bearer token (the shared RUNSTORE_TOKEN). Set Token
	// or TokenFile, not both.
	Token string
	// TokenFile holds the worker's Pod-bound token (RUNSTORE_TOKEN_FILE,
	// issue #1540). It is read on every RPC. The dispatcher writes it once
	// (an init container copies it), with a lifetime covering the whole Job.
	TokenFile string
}

// New dials the leader's RunStore gRPC server at cfg.Endpoint and returns a
// client. The caller owns the returned store for the process lifetime (the grpc
// client's connection closes on exit).
func New(cfg Config) (RunStore, error) {
	if cfg.Endpoint == "" {
		return nil, fmt.Errorf("runstore: an endpoint is required")
	}
	var creds credentials.PerRPCCredentials = bearerToken(cfg.Token)
	switch {
	case cfg.Token != "" && cfg.TokenFile != "":
		return nil, fmt.Errorf("runstore: set a token or a token file, not both")
	case cfg.TokenFile != "":
		if _, err := readTokenFile(cfg.TokenFile); err != nil {
			return nil, err
		}
		creds = tokenFile(cfg.TokenFile)
	}
	conn, err := grpc.NewClient(cfg.Endpoint,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(creds),
		// Surface a parked unary call (WaitForReady riding out a runstore
		// restart) in the logs; see logParkedUnaryCall. (#1228 root cause A.)
		grpc.WithChainUnaryInterceptor(logParkedUnaryCall),
		// A daemon rollout restarts the runstore server (its only endpoint
		// is the daemon Pod itself) and can hand the runstore Service a new
		// ClusterIP. Reconnect aggressively so the channel re-resolves DNS
		// and recovers within a rollout window instead of backing off up to
		// the 120s library default while an in-flight worker's saves fail.
		// (#1228 root cause A.)
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff: backoff.Config{
				BaseDelay:  500 * time.Millisecond,
				Multiplier: 1.6,
				Jitter:     0.2,
				MaxDelay:   5 * time.Second,
			},
			MinConnectTimeout: 5 * time.Second,
		}),
		grpc.WithDefaultCallOptions(
			grpc.MaxCallRecvMsgSize(maxMsgBytes),
			grpc.MaxCallSendMsgSize(maxMsgBytes),
			// Wait for the channel to recover from a transient runstore
			// restart rather than fast-failing an in-flight worker's save
			// with "connection refused" (the failure that lost partial work
			// on sharedinbox#707). Unary calls cap this wait with a per-call
			// timeout (client.go unaryCallTimeout) so a permanently-down
			// runstore still fails fast at preflight; the long-lived
			// output/stderr streams instead reconnect-and-replay in-band
			// (client.go streamWriter). The worker Job's
			// activeDeadlineSeconds is the ultimate backstop either way.
			// (#1228 root cause A.)
			grpc.WaitForReady(true),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("runstore: dial %q: %w", cfg.Endpoint, err)
	}
	return NewGRPCClient(conn), nil
}

// NewGRPCClient wraps an existing gRPC connection as a RunStore. It is the seam
// tests use to drive the client against an in-process (bufconn) server; New is
// the production entry point that dials.
func NewGRPCClient(conn grpc.ClientConnInterface) RunStore {
	return &grpcClient{c: runstorepb.NewRunStoreClient(conn)}
}
