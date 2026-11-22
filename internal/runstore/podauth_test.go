package runstore

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/guettli/agentloop/internal/runstore/runstorepb"
)

const (
	testShared   = "shared-s3cr3t"
	testPodToken = "pod-token-demo-7"
)

// podAuthServer serves a RunStore that accepts testShared and, through a fake
// PodAuthenticator, testPodToken as the worker of loop "demo" issue 7. It
// returns the base dir, a dial function per token and the authenticator's
// call counter.
func podAuthServer(t *testing.T) (string, func(token string) runstorepb.RunStoreClient, *atomic.Int32) {
	t.Helper()
	base := t.TempDir()
	var calls atomic.Int32
	podAuth := func(_ context.Context, token string) (PodCaller, error) {
		calls.Add(1)
		if token != testPodToken {
			return PodCaller{}, errors.New("unknown token")
		}
		return PodCaller{Pod: "worker-7", Loop: "demo", Issue: 7}, nil
	}
	lis := bufconn.Listen(1 << 20)
	go func() { _ = Serve(lis, base, base, testShared, WithPodAuthenticator(podAuth)) }()
	t.Cleanup(func() { _ = lis.Close() })
	dial := func(token string) runstorepb.RunStoreClient {
		conn, err := grpc.NewClient("passthrough:///bufnet",
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithPerRPCCredentials(bearerToken(token)))
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return runstorepb.NewRunStoreClient(conn)
	}
	return base, dial, &calls
}

func ref(loop string, issue int64) *runstorepb.RunRef {
	return &runstorepb.RunRef{Loop: loop, Issue: issue, RunTs: "20261121T000000Z"}
}

func wantCode(t *testing.T, what string, err error, want codes.Code) {
	t.Helper()
	if got := status.Code(err); got != want {
		t.Errorf("%s: got %v (%v), want %v", what, got, err, want)
	}
}

// TestPodTokenOwnRun: a worker reaches the handlers for its own loop and
// issue. A missing file comes back as NotFound, which proves the call got
// past auth.
func TestPodTokenOwnRun(t *testing.T) {
	_, dial, _ := podAuthServer(t)
	c := dial(testPodToken)
	ctx := context.Background()
	_, err := c.GetPrompt(ctx, ref("demo", 7))
	wantCode(t, "GetPrompt own run", err, codes.NotFound)
	_, err = c.GetConfig(ctx, ref("demo", 7))
	wantCode(t, "GetConfig own run", err, codes.NotFound)

	stream, err := c.PutOutput(ctx)
	if err != nil {
		t.Fatalf("PutOutput: %v", err)
	}
	if err := stream.Send(&runstorepb.WriteChunk{Ref: ref("demo", 7), Data: []byte("ok")}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	_, err = stream.CloseAndRecv()
	wantCode(t, "PutOutput own run", err, codes.OK)
}

// TestPodTokenOtherRunDenied is the point of #1540 step 1: the token of the
// worker for demo#7 cannot read or write another issue's or loop's run.
func TestPodTokenOtherRunDenied(t *testing.T) {
	base, dial, _ := podAuthServer(t)
	c := dial(testPodToken)
	ctx := context.Background()
	for _, r := range []*runstorepb.RunRef{ref("demo", 8), ref("other", 7), nil} {
		_, err := c.GetPrompt(ctx, r)
		wantCode(t, "GetPrompt "+r.String(), err, codes.PermissionDenied)
	}
	snap, err := c.GetSessionSnapshot(ctx, ref("demo", 8))
	if err != nil {
		t.Fatalf("GetSessionSnapshot: %v", err)
	}
	_, err = snap.Recv()
	wantCode(t, "GetSessionSnapshot other issue", err, codes.PermissionDenied)

	stream, err := c.PutOutput(ctx)
	if err != nil {
		t.Fatalf("PutOutput: %v", err)
	}
	_ = stream.Send(&runstorepb.WriteChunk{Ref: ref("demo", 8), Data: []byte("forged")})
	_, err = stream.CloseAndRecv()
	wantCode(t, "PutOutput other issue", err, codes.PermissionDenied)
	if _, err := os.Stat(filepath.Join(base, RunRef{Loop: "demo", Issue: 8, RunTS: "20261121T000000Z"}.Path(), OutputFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("forged output was written: %v", err)
	}
}

// TestPodTokenCannotSwitchRunMidStream: every chunk is checked, not only the
// first, so a stream opened for the worker's own run cannot continue into
// another one.
func TestPodTokenCannotSwitchRunMidStream(t *testing.T) {
	_, dial, _ := podAuthServer(t)
	stream, err := dial(testPodToken).PutSessionSnapshot(context.Background())
	if err != nil {
		t.Fatalf("PutSessionSnapshot: %v", err)
	}
	_ = stream.Send(&runstorepb.SnapshotChunk{Ref: ref("demo", 7), Data: []byte("a")})
	_ = stream.Send(&runstorepb.SnapshotChunk{Ref: ref("demo", 8), Data: []byte("b")})
	_, err = stream.CloseAndRecv()
	wantCode(t, "switched run mid-stream", err, codes.PermissionDenied)
}

// TestPodTokenLeaderOnlyMethods: staging the prompt stays with the leader,
// even for the worker's own run.
func TestPodTokenLeaderOnlyMethods(t *testing.T) {
	_, dial, _ := podAuthServer(t)
	_, err := dial(testPodToken).PutPrompt(context.Background(), &runstorepb.PutBytesRequest{Ref: ref("demo", 7), Data: []byte("x")})
	wantCode(t, "PutPrompt", err, codes.PermissionDenied)
}

// TestPodTokenOwnOutputAndConfig: agent.Run on the worker reads the
// output.json it just wrote back to parse the result, and records the agent
// that finally ran in its acpx-config. A worker may do both for its own run,
// and only its own.
func TestPodTokenOwnOutputAndConfig(t *testing.T) {
	base, dial, _ := podAuthServer(t)
	c := dial(testPodToken)
	ctx := context.Background()
	_, err := c.GetOutput(ctx, ref("demo", 7))
	wantCode(t, "GetOutput own run", err, codes.NotFound)
	_, err = c.GetOutput(ctx, ref("demo", 8))
	wantCode(t, "GetOutput other issue", err, codes.PermissionDenied)

	if err := os.MkdirAll(filepath.Join(base, RunRef{Loop: "demo", Issue: 7, RunTS: "20261121T000000Z"}.Path()), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = c.PutConfig(ctx, &runstorepb.PutBytesRequest{Ref: ref("demo", 7), Data: []byte("agent: gemini\n")})
	wantCode(t, "PutConfig own run", err, codes.OK)
	_, err = c.PutConfig(ctx, &runstorepb.PutBytesRequest{Ref: ref("demo", 8), Data: []byte("x")})
	wantCode(t, "PutConfig other issue", err, codes.PermissionDenied)
}

// TestPodTokenCredential: the credential RPCs stay open to workers until
// #1540 step 3; they are not keyed by a run.
func TestPodTokenCredential(t *testing.T) {
	_, dial, _ := podAuthServer(t)
	s, err := dial(testPodToken).GetCredential(context.Background(), &runstorepb.GetCredentialRequest{})
	if err != nil {
		t.Fatalf("GetCredential: %v", err)
	}
	for {
		_, err := s.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("GetCredential Recv: %v", err)
		}
	}
}

// TestSharedTokenKeepsFullAccess: until the shared token is retired, it may
// still do everything, so this change does not break any caller.
func TestSharedTokenKeepsFullAccess(t *testing.T) {
	_, dial, calls := podAuthServer(t)
	c := dial(testShared)
	ctx := context.Background()
	_, err := c.PutPrompt(ctx, &runstorepb.PutBytesRequest{Ref: ref("other", 1), Data: []byte("x")})
	wantCode(t, "PutPrompt", err, codes.OK)
	_, err = c.GetPrompt(ctx, ref("other", 1))
	wantCode(t, "GetPrompt", err, codes.OK)
	if n := calls.Load(); n != 0 {
		t.Errorf("shared token went through the pod authenticator %d times", n)
	}
}

// TestUnknownTokenRejected: a token neither shared nor accepted by the pod
// authenticator is Unauthenticated, as is no token.
func TestUnknownTokenRejected(t *testing.T) {
	_, dial, _ := podAuthServer(t)
	_, err := dial("nope").GetPrompt(context.Background(), ref("demo", 7))
	wantCode(t, "unknown token", err, codes.Unauthenticated)
	_, err = dial("").GetPrompt(context.Background(), ref("demo", 7))
	wantCode(t, "no token", err, codes.Unauthenticated)
}

// TestPodVerdictCached: several RPCs of one worker cost one TokenReview.
func TestPodVerdictCached(t *testing.T) {
	_, dial, calls := podAuthServer(t)
	c := dial(testPodToken)
	for range 3 {
		_, _ = c.GetPrompt(context.Background(), ref("demo", 7))
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("pod authenticator called %d times for 3 RPCs, want 1", n)
	}
}

// TestPodMethodsCoverService guards podMethods against a new RPC: every method
// must be decided on explicitly, so adding one fails here until someone says
// whether workers may call it.
func TestPodMethodsCoverService(t *testing.T) {
	leaderOnly := map[string]bool{
		runstorepb.RunStore_PutPrompt_FullMethodName: true,
	}
	desc := runstorepb.RunStore_ServiceDesc
	var all []string
	for _, m := range desc.Methods {
		all = append(all, "/"+desc.ServiceName+"/"+m.MethodName)
	}
	for _, s := range desc.Streams {
		all = append(all, "/"+desc.ServiceName+"/"+s.StreamName)
	}
	for _, m := range all {
		if podMethods[m] == leaderOnly[m] {
			t.Errorf("%s: decide whether worker Pods may call it (podMethods) or not (leaderOnly in this test)", m)
		}
	}
	if len(podMethods)+len(leaderOnly) != len(all) {
		t.Errorf("podMethods (%d) + leaderOnly (%d) != service methods (%d)", len(podMethods), len(leaderOnly), len(all))
	}
}

// TestRunTsTraversalRejected is the regression test for the review finding on
// #1540 step 1: path.Join cleans "..", so a RunTs with separators reached
// another issue's run (or left the data directory) while Loop and Issue still
// named the caller's own. It must fail for the pod token and the shared token
// alike, and must not read or create anything.
func TestRunTsTraversalRejected(t *testing.T) {
	base, dial, _ := podAuthServer(t)
	victim := filepath.Join(base, RunRef{Loop: "demo", Issue: 8, RunTS: "v"}.Path())
	if err := os.MkdirAll(victim, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(victim, PromptFile), []byte("SECRET-8"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	evil := []string{"x/../../8.meta/run-v", "../8.meta/run-v", "x/../../../../../../escaped", `x\..\y`, "..", ".", ""}
	for _, token := range []string{testPodToken, testShared} {
		c := dial(token)
		for _, ts := range evil {
			r := &runstorepb.RunRef{Loop: "demo", Issue: 7, RunTs: ts}
			got, err := c.GetPrompt(ctx, r)
			if err == nil {
				t.Errorf("token %s, RunTs %q: GetPrompt returned %q", token, ts, got.GetData())
			}
			stream, err := c.PutStderr(ctx)
			if err != nil {
				t.Fatalf("PutStderr: %v", err)
			}
			_ = stream.Send(&runstorepb.WriteChunk{Ref: r, Data: []byte("planted")})
			if _, err := stream.CloseAndRecv(); err == nil {
				t.Errorf("token %s, RunTs %q: PutStderr succeeded", token, ts)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(base), "escaped")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a file escaped the data directory: %v", err)
	}
}

// TestSharedTokenRejectsBadLoop: the loop is a path segment too.
func TestSharedTokenRejectsBadLoop(t *testing.T) {
	_, dial, _ := podAuthServer(t)
	for _, loop := range []string{"../other", "a/b", "..", ""} {
		_, err := dial(testShared).GetPrompt(context.Background(), &runstorepb.RunRef{Loop: loop, Issue: 1, RunTs: "t"})
		wantCode(t, "loop "+loop, err, codes.InvalidArgument)
	}
}

// TestPodAuthWithoutSharedToken: with only the pod authenticator configured,
// auth stays on; an unauthenticated call is refused rather than let through.
func TestPodAuthWithoutSharedToken(t *testing.T) {
	a := newAuthenticator("", func(context.Context, string) (PodCaller, error) { return PodCaller{}, errors.New("no") })
	if !a.enabled() {
		t.Fatal("auth disabled with a pod authenticator set")
	}
}

// TestNonBearerHeaderRejected: only "Bearer <token>" counts.
func TestNonBearerHeaderRejected(t *testing.T) {
	a := newAuthenticator(testShared, nil)
	for _, h := range []string{testShared, "Basic " + testShared, "Bearer ", "bearer " + testShared} {
		ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", h))
		if _, err := a.authenticate(ctx); status.Code(err) != codes.Unauthenticated {
			t.Errorf("header %q: got %v, want Unauthenticated", h, err)
		}
	}
}

// TestPodVerdictExpires: a cached verdict is not used past its TTL, so a
// token is reviewed again (and fails once its Pod is gone).
func TestPodVerdictExpires(t *testing.T) {
	var calls int
	now := time.Unix(1_800_000_000, 0)
	a := newAuthenticator("", func(context.Context, string) (PodCaller, error) {
		calls++
		return PodCaller{Pod: "p", Loop: "demo", Issue: 7}, nil
	})
	a.now = func() time.Time { return now }
	ctx := context.Background()
	for range 2 {
		if _, err := a.podCaller(ctx, "t"); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(podVerdictTTL)
	if _, err := a.podCaller(ctx, "t"); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Errorf("authenticator called %d times, want 2 (cached once, then expired)", calls)
	}
}
