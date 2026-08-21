package runstore

import (
	"fmt"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/guettli/agentloop/internal/runstore/runstorepb"
)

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
			grpc.WithDefaultCallOptions(
				grpc.MaxCallRecvMsgSize(maxMsgBytes),
				grpc.MaxCallSendMsgSize(maxMsgBytes),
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
