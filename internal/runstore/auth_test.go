package runstore

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// TestServeRequiresToken verifies the bearer-token gate: a client without the
// token is rejected Unauthenticated before reaching any handler, and a client
// with the token reaches the handler (a missing file then surfaces as
// os.ErrNotExist, proving the call went through).
func TestServeRequiresToken(t *testing.T) {
	base := t.TempDir()
	lis := bufconn.Listen(1 << 20)
	go func() { _ = Serve(lis, base, base, "s3cr3t") }()
	t.Cleanup(func() { _ = lis.Close() })
	dialer := func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }
	runDir := filepath.Join(base, "demo", "issues", "1.meta", "run-x")

	// No token → Unauthenticated.
	noTok, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(dialer), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = noTok.Close() })
	if _, err := NewGRPCClient(noTok).GetPrompt(runDir); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("without token: got %v, want Unauthenticated", err)
	}

	// Correct token → handler runs; missing file → os.ErrNotExist.
	withTok, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(dialer), grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(bearerToken("s3cr3t")))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = withTok.Close() })
	if _, err := NewGRPCClient(withTok).GetPrompt(runDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("with token, missing file: got %v, want os.ErrNotExist", err)
	}
}
