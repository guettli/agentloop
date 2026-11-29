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

const testPodToken = "pod-token-demo-7"

// testTransientToken makes the fake authenticator fail without a verdict, as
// when the apiserver is unreachable.
const testTransientToken = "pod-token-apiserver-down"

// testBearer attaches "authorization: Bearer <token>" to every call; an
// empty token attaches nothing.
type testBearer string

func (t testBearer) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	if t == "" {
		return nil, nil
	}
	return map[string]string{"authorization": "Bearer " + string(t)}, nil
}

func (testBearer) RequireTransportSecurity() bool { return false }

// serveTest serves a RunStore with opts and returns the base dir and a dial
// function per token.
func serveTest(t *testing.T, opts ...ServerOption) (string, func(token string) runstorepb.RunStoreClient) {
	t.Helper()
	base := t.TempDir()
	lis := bufconn.Listen(1 << 20)
	go func() { _ = Serve(lis, base, base, opts...) }()
	t.Cleanup(func() { _ = lis.Close() })
	dial := func(token string) runstorepb.RunStoreClient {
		conn, err := grpc.NewClient("passthrough:///bufnet",
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithPerRPCCredentials(testBearer(token)))
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return runstorepb.NewRunStoreClient(conn)
	}
	return base, dial
}

// podAuthServer serves a RunStore that, through a fake PodAuthenticator,
// accepts testPodToken as the worker of loop "demo" issue 7 and nothing else.
// It returns the base dir, a dial function per token and the authenticator's
// call counter.
func podAuthServer(t *testing.T) (string, func(token string) runstorepb.RunStoreClient, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	podAuth := func(_ context.Context, token string) (PodCaller, error) {
		calls.Add(1)
		if token == testTransientToken {
			return PodCaller{}, errors.New("apiserver unreachable")
		}
		if token != testPodToken {
			return PodCaller{}, Rejected("unknown token")
		}
		return PodCaller{Pod: "worker-7", Loop: "demo", Issue: 7}, nil
	}
	base, dial := serveTest(t, WithPodAuthenticator(podAuth))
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
	_, dial, _ := podAuthServer(t)
	c := dial(testPodToken)
	ctx := context.Background()
	_, err := c.GetOutput(ctx, ref("demo", 7))
	wantCode(t, "GetOutput own run", err, codes.NotFound)
	_, err = c.GetOutput(ctx, ref("demo", 8))
	wantCode(t, "GetOutput other issue", err, codes.PermissionDenied)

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

// TestSharedTokenGone: the retired shared RUNSTORE_TOKEN is just an unknown
// token now (#1540).
func TestSharedTokenGone(t *testing.T) {
	_, dial, _ := podAuthServer(t)
	_, err := dial("shared-s3cr3t").PutPrompt(context.Background(), &runstorepb.PutBytesRequest{Ref: ref("other", 1), Data: []byte("x")})
	wantCode(t, "old shared token", err, codes.Unauthenticated)
}

// TestUnknownTokenRejected: a token the pod authenticator does not accept is
// Unauthenticated, as is no token.
func TestUnknownTokenRejected(t *testing.T) {
	_, dial, _ := podAuthServer(t)
	_, err := dial("nope").GetPrompt(context.Background(), ref("demo", 7))
	wantCode(t, "unknown token", err, codes.Unauthenticated)
	_, err = dial("").GetPrompt(context.Background(), ref("demo", 7))
	wantCode(t, "no token", err, codes.Unauthenticated)
}

// TestUnverifiedTokenUnavailable: an authenticator that cannot reach a
// verdict answers Unavailable, which the worker's client retries, not
// Unauthenticated, which fails the run (#1591). Nothing is cached, so the
// next call asks again.
func TestUnverifiedTokenUnavailable(t *testing.T) {
	_, dial, calls := podAuthServer(t)
	c := dial(testTransientToken)
	for range 2 {
		_, err := c.GetPrompt(context.Background(), ref("demo", 7))
		wantCode(t, "unverified token", err, codes.Unavailable)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("authenticator called %d times, want 2 (no verdict is cached)", n)
	}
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
// named the caller's own. It must fail for a pod token and, through runDir's
// own check, even on a server without auth, and must not read or create
// anything.
func TestRunTsTraversalRejected(t *testing.T) {
	for _, mode := range []string{"pod token", "no auth"} {
		t.Run(mode, func(t *testing.T) { testRunTsTraversal(t, mode == "no auth") })
	}
}

func testRunTsTraversal(t *testing.T, noAuth bool) {
	base, dial, _ := podAuthServer(t)
	token := testPodToken
	if noAuth {
		base, dial = serveTest(t, WithoutAuth())
		token = ""
	}
	victim := filepath.Join(base, RunRef{Loop: "demo", Issue: 8, RunTS: "v"}.Path())
	if err := os.MkdirAll(victim, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(victim, PromptFile), []byte("SECRET-8"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	evil := []string{"x/../../8.meta/run-v", "../8.meta/run-v", "x/../../../../../../escaped", `x\..\y`, "..", ".", ""}
	{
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

// TestBadLoopRejected: the loop is a path segment too, refused by runDir for
// every caller, even without auth.
func TestBadLoopRejected(t *testing.T) {
	_, dial := serveTest(t, WithoutAuth())
	for _, loop := range []string{"../other", "a/b", "..", ""} {
		_, err := dial("").GetPrompt(context.Background(), &runstorepb.RunRef{Loop: loop, Issue: 1, RunTs: "t"})
		wantCode(t, "loop "+loop, err, codes.InvalidArgument)
	}
}

// TestAuthEnabled: auth is on exactly when a pod authenticator is set.
func TestAuthEnabled(t *testing.T) {
	if !newAuthenticator(func(context.Context, string) (PodCaller, error) { return PodCaller{}, errors.New("no") }).enabled() {
		t.Error("auth disabled with a pod authenticator set")
	}
	if newAuthenticator(nil).enabled() {
		t.Error("auth enabled without a pod authenticator")
	}
}

// TestNonBearerHeaderRejected: only "Bearer <token>" counts.
func TestNonBearerHeaderRejected(t *testing.T) {
	a := newAuthenticator(func(_ context.Context, token string) (PodCaller, error) {
		return PodCaller{Pod: "p", Loop: "demo", Issue: 7}, nil
	})
	for _, h := range []string{testPodToken, "Basic " + testPodToken, "Bearer ", "bearer " + testPodToken} {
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
	a := newAuthenticator(func(context.Context, string) (PodCaller, error) {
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

// TestPodTokenBoundToRun: a Pod whose run and session the leader recorded
// (#1540) reaches only that run and that session's snapshot, not another run
// or session of the same issue.
func TestPodTokenBoundToRun(t *testing.T) {
	const ownTS, otherTS = "20261121T000000Z", "20261120T000000Z"
	podAuth := func(_ context.Context, token string) (PodCaller, error) {
		if token != testPodToken {
			return PodCaller{}, Rejected("unknown token")
		}
		return PodCaller{Pod: "worker-7", Loop: "demo", Issue: 7, RunTS: ownTS, Session: "agentloop-demo-issue-7-code"}, nil
	}
	_, dial := serveTest(t, WithPodAuthenticator(podAuth))
	c := dial(testPodToken)
	ctx := context.Background()
	at := func(ts string) *runstorepb.RunRef { return &runstorepb.RunRef{Loop: "demo", Issue: 7, RunTs: ts} }
	ownSess := SessionSnapshotRunTS("agentloop-demo-issue-7-code")

	_, err := c.GetPrompt(ctx, at(ownTS))
	wantCode(t, "GetPrompt own run", err, codes.NotFound)
	_, err = c.GetPrompt(ctx, at(otherTS))
	wantCode(t, "GetPrompt other run of the issue", err, codes.PermissionDenied)
	_, err = c.GetPrompt(ctx, at(ownSess))
	wantCode(t, "GetPrompt at the session key", err, codes.PermissionDenied)

	snapshot := func(ts string) error {
		s, err := c.GetSessionSnapshot(ctx, at(ts))
		if err != nil {
			return err
		}
		_, err = s.Recv()
		return err
	}
	wantCode(t, "GetSessionSnapshot own session", snapshot(ownSess), codes.NotFound)
	wantCode(t, "GetSessionSnapshot other session", snapshot(SessionSnapshotRunTS("agentloop-demo-issue-7-review")), codes.PermissionDenied)
	wantCode(t, "GetSessionSnapshot at the run", snapshot(ownTS), codes.PermissionDenied)

	stream, err := c.PutOutput(ctx)
	if err != nil {
		t.Fatalf("PutOutput: %v", err)
	}
	_ = stream.Send(&runstorepb.WriteChunk{Ref: at(otherTS), Data: []byte("forged")})
	_, err = stream.CloseAndRecv()
	wantCode(t, "PutOutput other run of the issue", err, codes.PermissionDenied)
	stderr, err := c.PutStderr(ctx)
	if err != nil {
		t.Fatalf("PutStderr: %v", err)
	}
	_ = stderr.Send(&runstorepb.WriteChunk{Ref: at(ownTS), Data: []byte("own")})
	_ = stderr.Send(&runstorepb.WriteChunk{Ref: at(otherTS), Data: []byte("forged")})
	_, err = stderr.CloseAndRecv()
	wantCode(t, "PutStderr switching to another run of the issue", err, codes.PermissionDenied)

	snap, err := c.PutSessionSnapshot(ctx)
	if err != nil {
		t.Fatalf("PutSessionSnapshot: %v", err)
	}
	_ = snap.Send(&runstorepb.SnapshotChunk{Ref: at(ownSess), Data: []byte("tree")})
	_, err = snap.CloseAndRecv()
	wantCode(t, "PutSessionSnapshot own session", err, codes.OK)
}
