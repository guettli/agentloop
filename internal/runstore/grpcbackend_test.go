package runstore_test

import (
	"context"
	"net"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/guettli/agentloop/internal/runstore"
)

// TestGRPCConformance drives the same conformance suite the fs backend passes
// against the grpc backend over an in-process (bufconn) client↔server, so every
// round-trip really crosses the wire and lands on the server's PVC dir.
func TestGRPCConformance(t *testing.T) {
	base := t.TempDir()
	lis := bufconn.Listen(1 << 20)
	go func() { _ = runstore.Serve(lis, base, "") }()
	t.Cleanup(func() { _ = lis.Close() })

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := runstore.NewGRPCClient(conn)

	var n int64
	runConformance(t, func(t *testing.T) (runstore.RunStore, string) {
		id := atomic.AddInt64(&n, 1)
		// A valid <base>/<loop>/issues/<N>.meta/run-<ts> path: the client parses the
		// tail into a RunRef, the server maps it back under base to the same dir.
		return client, filepath.Join(base, "demo", "issues", "1.meta", "run-"+strconv.FormatInt(id, 10))
	})
}
