package runstore

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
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

// Backend selects a RunStore implementation. The rollout (issue #1089) is staged
// behind --storage-backend: "fs" stays the default until the gRPC path is proven,
// then the default flips to "grpc" and "fs" is removed.
type Backend string

const (
	// BackendFS keeps today's behaviour: every file lives on the shared
	// filesystem (the RWX PVC).
	BackendFS Backend = "fs"
	// BackendGRPC routes the worker's file I/O over gRPC to the leader, which
	// holds the only PVC. Selected on PV-free worker Pods.
	BackendGRPC Backend = "grpc"
)

// ParseBackend validates a --storage-backend value.
func ParseBackend(s string) (Backend, error) {
	switch Backend(s) {
	case BackendFS:
		return BackendFS, nil
	case BackendGRPC:
		return BackendGRPC, nil
	default:
		return "", fmt.Errorf("runstore: unknown storage backend %q (want %q or %q)", s, BackendFS, BackendGRPC)
	}
}

// Config carries the connection parameters the grpc backend needs. It is
// ignored by the fs backend.
type Config struct {
	// Endpoint is the leader's RunStore gRPC address (host:port).
	Endpoint string
	// Token is the per-run bearer token the worker presents; the leader's
	// server rejects calls without it.
	Token string
}

// New returns the RunStore for the selected backend. The fs backend needs no
// config; the grpc backend dials cfg.Endpoint. The caller owns the returned
// store for the process lifetime (the grpc client's connection closes on exit).
func New(b Backend, cfg Config) (RunStore, error) {
	switch b {
	case BackendFS:
		return FS{}, nil
	case BackendGRPC:
		if cfg.Endpoint == "" {
			return nil, fmt.Errorf("runstore: grpc backend requires an endpoint")
		}
		conn, err := grpc.NewClient(cfg.Endpoint,
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithPerRPCCredentials(bearerToken(cfg.Token)),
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
	default:
		return nil, fmt.Errorf("runstore: unknown backend %q", b)
	}
}

// NewGRPCClient wraps an existing gRPC connection as a RunStore. It is the seam
// tests use to drive the client against an in-process (bufconn) server; New is
// the production entry point that dials.
func NewGRPCClient(conn grpc.ClientConnInterface) RunStore {
	return &grpcClient{c: runstorepb.NewRunStoreClient(conn)}
}
