package runstore

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/guettli/agentloop/internal/runstore/runstorepb"
)

func TestRejected(t *testing.T) {
	err := Rejected("get Pod %s: %w", "p-1", io.EOF)
	if !IsRejected(err) || !errors.Is(err, io.EOF) {
		t.Fatalf("err %v: want a rejection that still wraps io.EOF", err)
	}
	if got, want := err.Error(), "get Pod p-1: EOF: "+ErrTokenRejected.Error(); got != want {
		t.Errorf("message %q, want %q", got, want)
	}
	if IsRejected(errors.New("apiserver down")) || IsRejected(nil) {
		t.Error("a plain error or nil counts as a rejection")
	}
}

// TestClientRetriesUnavailable: with the client's service config, an RPC the
// leader answers Unavailable (it could not check the token yet) is retried
// and succeeds once the authenticator recovers (#1591).
func TestClientRetriesUnavailable(t *testing.T) {
	var calls atomic.Int32
	podAuth := func(_ context.Context, token string) (PodCaller, error) {
		if calls.Add(1) <= 2 {
			return PodCaller{}, errors.New("apiserver unreachable")
		}
		return PodCaller{Pod: "worker-7", Loop: "demo", Issue: 7}, nil
	}
	base := t.TempDir()
	lis := bufconn.Listen(1 << 20)
	go func() { _ = Serve(lis, base, base, WithPodAuthenticator(podAuth)) }()
	t.Cleanup(func() { _ = lis.Close() })
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(testBearer(testPodToken)),
		grpc.WithDefaultServiceConfig(retryServiceConfig))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_, err = runstorepb.NewRunStoreClient(conn).GetPrompt(context.Background(), ref("demo", 7))
	// The run has no prompt staged, so NotFound is the answer once the
	// token is accepted; Unavailable would mean no retry happened.
	if c := status.Code(err); c == codes.Unavailable || c == codes.Unauthenticated {
		t.Fatalf("GetPrompt: %v, want it retried past the authenticator outage", err)
	}
	if n := calls.Load(); n != 3 {
		t.Errorf("authenticator called %d times, want 3", n)
	}
}
