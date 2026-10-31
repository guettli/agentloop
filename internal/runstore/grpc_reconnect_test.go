package runstore_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/guettli/agentloop/internal/runstore"
	"github.com/guettli/agentloop/internal/runstore/runstorepb"
)

// TestGRPCSurvivesRunstoreRestart guards #1228 root cause A: a daemon rollout
// restarts the runstore server (its only endpoint is the daemon Pod) and can
// hand the runstore Service a new ClusterIP. An in-flight worker must NOT die on
// the first "connection refused" — it lost partial work on sharedinbox#707.
// With the backend's fast reconnect + WaitForReady options, the worker's save
// after the restart waits for the channel to recover and lands on the (shared,
// PVC-backed) new server instead of failing.
func TestGRPCSurvivesRunstoreRestart(t *testing.T) {
	base := t.TempDir() // the runstore PVC — survives the rollout intact.
	runDir := filepath.Join(base, "demo", "issues", "1.meta", "run-20260827T103812.000000000Z")

	// A swappable listener + server models the runstore Pod behind a stable
	// Service name: the rollout replaces the backing Pod (Stop breaks the
	// established connection, as a Pod delete would), but the client keeps
	// dialing the same target and must reconnect to whatever is current.
	var lis atomic.Pointer[bufconn.Listener]
	var srv atomic.Pointer[grpc.Server]
	start := func() {
		l := bufconn.Listen(1 << 20)
		s := grpc.NewServer()
		runstorepb.RegisterRunStoreServer(s, runstore.NewServer(base, base))
		lis.Store(l)
		srv.Store(s)
		go func() { _ = s.Serve(l) }()
	}
	start()
	t.Cleanup(func() { srv.Load().Stop() })

	// Mirror backend.New's production dial options (the behavior under test),
	// but route the connection through the swappable in-memory listener and
	// shrink the reconnect delays so the test is fast.
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.Load().DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff:           backoff.Config{BaseDelay: 20 * time.Millisecond, Multiplier: 1.6, Jitter: 0.2, MaxDelay: 100 * time.Millisecond},
			MinConnectTimeout: 100 * time.Millisecond,
		}),
		grpc.WithDefaultCallOptions(grpc.WaitForReady(true)),
	)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := runstore.NewGRPCClient(conn)

	// First save lands on the original server.
	if _, err := client.PutConfig(runDir, []byte("v1")); err != nil {
		t.Fatalf("PutConfig before restart: %v", err)
	}

	// Daemon rollout begins: the old runstore Pod dies. Stop tears down the
	// live connection (as a Pod delete would) and the listener is closed, so
	// dials fail until a replacement comes up — the channel enters
	// TRANSIENT_FAILURE.
	srv.Load().Stop()
	_ = lis.Load().Close()

	// The in-flight worker issues its save *during* the outage window, before
	// the replacement Pod is up. With WaitForReady it parks on the recovering
	// channel; without it (a regression) it fast-fails with Unavailable now.
	done := make(chan error, 1)
	go func() {
		_, err := client.PutConfig(runDir, []byte("v2"))
		done <- err
	}()

	// Confirm the save is still in flight (parked, not fast-failed) across the
	// gap, then bring up the replacement Pod on a fresh listener (a new
	// "ClusterIP"), backed by the same PVC.
	select {
	case err := <-done:
		t.Fatalf("save returned during the runstore outage (want it to wait for reconnect): err=%v", err)
	case <-time.After(300 * time.Millisecond):
	}
	start()

	// The parked save must now recover on the replacement server. Bound it so a
	// regression (dropping WaitForReady, or the 120s default backoff) surfaces
	// as a timeout here instead of a hang.
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("PutConfig after restart: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("save did not recover after runstore restart")
	}

	// The recovered save is durable on the new server's shared PVC.
	got, err := client.GetConfig(runDir)
	if err != nil {
		t.Fatalf("GetConfig after restart: %v", err)
	}
	if string(got) != "v2" {
		t.Fatalf("GetConfig after restart = %q, want %q", got, "v2")
	}
}

// TestGRPCOutputStreamSurvivesRunstoreRestart guards #1228 root cause A for the
// dominant artifact: the worker wires OutputWriter to the agent's live stdout
// for the whole run, so it is a long-lived client stream — WaitForReady cannot
// resurrect it once a rollout tears down its transport. The streamWriter must
// instead reconnect and replay so a restart mid-stream is invisible to the
// caller and the final output is byte-for-byte correct.
func TestGRPCOutputStreamSurvivesRunstoreRestart(t *testing.T) {
	base := t.TempDir() // the runstore PVC — survives the rollout intact.
	runDir := filepath.Join(base, "demo", "issues", "1.meta", "run-20260827T103812.000000000Z")

	// Capture slog so we can assert the reconnect leaves an observable trace —
	// the whole point of #1228's A-resilience being logged (workers export these
	// via OTLP, so they are countable like the poison-pill errors were).
	// The sink is the global logger, which grpc and streamWriter goroutines
	// write to while the test reads it, so it is locked (issue #1480).
	var logs syncBuffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	var lis atomic.Pointer[bufconn.Listener]
	var srv atomic.Pointer[grpc.Server]
	start := func() {
		l := bufconn.Listen(1 << 20)
		s := grpc.NewServer()
		runstorepb.RegisterRunStoreServer(s, runstore.NewServer(base, base))
		lis.Store(l)
		srv.Store(s)
		go func() { _ = s.Serve(l) }()
	}
	start()
	t.Cleanup(func() { srv.Load().Stop() })

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.Load().DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff:           backoff.Config{BaseDelay: 20 * time.Millisecond, Multiplier: 1.6, Jitter: 0.2, MaxDelay: 100 * time.Millisecond},
			MinConnectTimeout: 100 * time.Millisecond,
		}),
		// MaxRetryRPCBufferSize(0) pins the code path under test. grpc-go keeps
		// its own replay buffer (256KB by default) and may *transparently* retry
		// a stream the server had not processed yet — replaying these few test
		// bytes itself, so streamWriter.reconnect never runs and the assertion
		// below has nothing to find. Whether that happens is a race with the
		// server reading the first chunk, which made this test flaky. A real
		// agent stream is megabytes and blows past grpc's buffer within the
		// first second, committing the attempt and leaving the restart entirely
		// to streamWriter; a zero buffer reproduces that from the first chunk.
		grpc.WithDefaultCallOptions(grpc.WaitForReady(true), grpc.MaxRetryRPCBufferSize(0)),
	)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := runstore.NewGRPCClient(conn)

	out, err := client.OutputWriter(runDir)
	if err != nil {
		t.Fatalf("OutputWriter: %v", err)
	}

	// First half of the agent's output streams onto the original server.
	if _, err := out.Write([]byte("part1-")); err != nil {
		t.Fatalf("Write before restart: %v", err)
	}

	// Rollout mid-stream: the runstore Pod dies, tearing down this stream's
	// transport (WaitForReady is powerless here — the stream already exists).
	srv.Load().Stop()
	_ = lis.Load().Close()

	// The agent keeps producing output during the outage. The streamWriter must
	// absorb the teardown in-band (reconnect + replay) rather than returning an
	// error to exec's stdout copier — which would kill the run.
	done := make(chan error, 1)
	go func() {
		if _, werr := out.Write([]byte("part2")); werr != nil {
			done <- werr
			return
		}
		done <- out.Close()
	}()

	// Confirm the write is parked (not fast-failed) across the gap, then bring
	// up the replacement runstore on a fresh listener, same PVC.
	select {
	case err := <-done:
		t.Fatalf("Write/Close returned during the runstore outage (want reconnect): err=%v", err)
	case <-time.After(300 * time.Millisecond):
	}
	start()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Write/Close after restart: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("output stream did not recover after runstore restart")
	}

	// The replayed stream reproduced the full output on the replacement server.
	got, err := client.GetOutput(runDir)
	if err != nil {
		t.Fatalf("GetOutput after restart: %v", err)
	}
	if string(got) != "part1-part2" {
		t.Fatalf("GetOutput after restart = %q, want %q", got, "part1-part2")
	}

	// The reconnect must be observable: a "reconnected" event tagged with the
	// stream and issue so a rollout-during-run is auditable in prod.
	if out := logs.String(); !strings.Contains(out, "runstore stream reconnected") ||
		!strings.Contains(out, `"stream":"output"`) {
		t.Fatalf("expected a logged reconnect event tagged stream=output; got:\n%s", out)
	}
}

// dialSwappable dials the in-memory listener with backend.New's production call
// options (WaitForReady + fast reconnect), shared by the restore-download tests
// below. The caller closes the returned conn.
func dialSwappable(t *testing.T, lis *bufconn.Listener) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff:           backoff.Config{BaseDelay: 20 * time.Millisecond, Multiplier: 1.6, Jitter: 0.2, MaxDelay: 100 * time.Millisecond},
			MinConnectTimeout: 100 * time.Millisecond,
		}),
		grpc.WithDefaultCallOptions(grpc.WaitForReady(true)),
	)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// TestGRPCRestoreDownloadRidesOutRunstoreRestart guards issue #754: the restore
// READ path (GetSessionSnapshot / GetCredential the worker runs at startup) had
// no cover for a runstore restart, unlike the output WRITE path (#1228). A daemon
// rollout that severed an in-flight download surfaced as
// "connection reset by peer" mid restoreCredential/restoreEnv, crashed the worker,
// and after two crashes escalated a healthy issue to NeedSupervisor. restoreDownload
// must re-fetch the whole archive on a codes.Unavailable tear and return the
// complete, correct bytes.
func TestGRPCRestoreDownloadRidesOutRunstoreRestart(t *testing.T) {
	base := t.TempDir()
	runDir := filepath.Join(base, "demo", "issues", "1.meta", "run-20260827T103812.000000000Z")

	// Fail the FIRST call of each restore RPC with Unavailable (the class a
	// severed connection reports), then pass through — modelling one rollout
	// window that recovers. Keyed by method so Put (the seed) is never failed.
	var failedOnce sync.Map
	interceptor := func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		restoreMethod := info.FullMethod == runstorepb.RunStore_GetSessionSnapshot_FullMethodName ||
			info.FullMethod == runstorepb.RunStore_GetCredential_FullMethodName
		if _, seen := failedOnce.LoadOrStore(info.FullMethod, true); !seen && restoreMethod {
			return status.Error(codes.Unavailable, "simulated runstore restart: connection reset by peer")
		}
		return handler(srv, ss)
	}
	l := bufconn.Listen(1 << 20)
	s := grpc.NewServer(grpc.StreamInterceptor(interceptor))
	runstorepb.RegisterRunStoreServer(s, runstore.NewServer(base, base))
	go func() { _ = s.Serve(l) }()
	t.Cleanup(s.Stop)

	client := runstore.NewGRPCClient(dialSwappable(t, l))

	// Seed a multi-chunk session snapshot on the PVC (Put is not intercepted).
	want := bytes.Repeat([]byte("session-snapshot-bytes;"), 8000) // ~184 KB
	if err := client.PutSessionSnapshot(runDir, bytes.NewReader(want)); err != nil {
		t.Fatalf("seed PutSessionSnapshot: %v", err)
	}

	// The worker's restore hits the injected Unavailable on its first attempt
	// and must recover to the full archive rather than crashing.
	rc, err := client.GetSessionSnapshot(runDir)
	if err != nil {
		t.Fatalf("GetSessionSnapshot rode out no restart: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("read restored snapshot: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("restored snapshot = %d bytes, want %d (byte-mismatch after retry)", len(got), len(want))
	}

	// The credential restore (the exact #754 stack) shares restoreDownload; its
	// first call is likewise failed and must recover (an unauthenticated leader
	// yields an empty archive, which is a valid restore).
	cs, ok := client.(runstore.CredentialSyncer)
	if !ok {
		t.Fatal("grpc client does not implement CredentialSyncer")
	}
	crc, err := cs.GetCredential()
	if err != nil {
		t.Fatalf("GetCredential rode out no restart: %v", err)
	}
	_ = crc.Close()
}

// TestGRPCRestoreDownloadNotFoundSurfacesWithoutRetry: a missing snapshot is a
// normal outcome (restoreEnv reads it as "no prior session"), not a transient
// fault, so restoreDownload must return os.ErrNotExist immediately and call the
// server exactly once — never burning the reconnect budget on it (issue #754).
func TestGRPCRestoreDownloadNotFoundSurfacesWithoutRetry(t *testing.T) {
	base := t.TempDir()
	runDir := filepath.Join(base, "demo", "issues", "9.meta", "run-20260827T103812.000000000Z")

	var getCalls atomic.Int32
	interceptor := func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if info.FullMethod == runstorepb.RunStore_GetSessionSnapshot_FullMethodName {
			getCalls.Add(1)
		}
		return handler(srv, ss)
	}
	l := bufconn.Listen(1 << 20)
	s := grpc.NewServer(grpc.StreamInterceptor(interceptor))
	runstorepb.RegisterRunStoreServer(s, runstore.NewServer(base, base))
	go func() { _ = s.Serve(l) }()
	t.Cleanup(s.Stop)

	client := runstore.NewGRPCClient(dialSwappable(t, l))

	start := time.Now()
	_, err := client.GetSessionSnapshot(runDir) // nothing was ever stored here
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("GetSessionSnapshot on a missing snapshot = %v, want os.ErrNotExist", err)
	}
	if n := getCalls.Load(); n != 1 {
		t.Fatalf("server GetSessionSnapshot calls = %d, want 1 (not-found must not retry)", n)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("not-found took %s — it should return immediately, not ride the retry budget", elapsed)
	}
}

// tearAfterFirstSend wraps a server stream so its SendMsg succeeds once and then
// returns codes.Unavailable — modelling a transport reset AFTER some chunks have
// already reached the client, the literal #754 shape (the tear surfaces through
// snapshotReader.Read mid io.Copy, not at RPC establishment).
type tearAfterFirstSend struct {
	grpc.ServerStream
	sent int
}

func (w *tearAfterFirstSend) SendMsg(m any) error {
	if w.sent >= 1 {
		return status.Error(codes.Unavailable, "simulated mid-stream reset: connection reset by peer")
	}
	w.sent++
	return w.ServerStream.SendMsg(m)
}

// TestGRPCRestoreDownloadRidesOutMidStreamTear is the high-fidelity companion to
// TestGRPCRestoreDownloadRidesOutRunstoreRestart: the failure lands DURING the
// download (after the client has already consumed the first chunk), exactly as a
// severed runstore connection does mid restoreCredential/restoreEnv (#754), not at
// call establishment. restoreDownload must discard the partial spill and re-fetch
// the whole, byte-correct archive.
func TestGRPCRestoreDownloadRidesOutMidStreamTear(t *testing.T) {
	base := t.TempDir()
	runDir := filepath.Join(base, "demo", "issues", "2.meta", "run-20260827T103812.000000000Z")

	var torn sync.Map // fail the first GetSessionSnapshot mid-stream, then pass through
	interceptor := func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if info.FullMethod == runstorepb.RunStore_GetSessionSnapshot_FullMethodName {
			if _, seen := torn.LoadOrStore(info.FullMethod, true); !seen {
				return handler(srv, &tearAfterFirstSend{ServerStream: ss})
			}
		}
		return handler(srv, ss)
	}
	l := bufconn.Listen(1 << 20)
	s := grpc.NewServer(grpc.StreamInterceptor(interceptor))
	runstorepb.RegisterRunStoreServer(s, runstore.NewServer(base, base))
	go func() { _ = s.Serve(l) }()
	t.Cleanup(s.Stop)

	client := runstore.NewGRPCClient(dialSwappable(t, l))

	// Span several chunkBytes (1 MiB) chunks so the tear after the first send is
	// genuinely mid-stream, past the client's initial peek.
	want := bytes.Repeat([]byte("A"), 3*(1<<20)+123)
	if err := client.PutSessionSnapshot(runDir, bytes.NewReader(want)); err != nil {
		t.Fatalf("seed PutSessionSnapshot: %v", err)
	}

	rc, err := client.GetSessionSnapshot(runDir)
	if err != nil {
		t.Fatalf("GetSessionSnapshot did not ride out the mid-stream tear: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("read restored snapshot: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("restored snapshot = %d bytes, want %d (mismatch after mid-stream retry)", len(got), len(want))
	}
}

// TestGRPCRestoreDownloadNonUnavailableSurfacesImmediately: a status other than
// Unavailable (here codes.Internal) is not something a reconnect fixes, so
// restoreDownload must surface it at once — one server call, no budget spent.
func TestGRPCRestoreDownloadNonUnavailableSurfacesImmediately(t *testing.T) {
	base := t.TempDir()
	runDir := filepath.Join(base, "demo", "issues", "3.meta", "run-20260827T103812.000000000Z")

	var calls atomic.Int32
	interceptor := func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if info.FullMethod == runstorepb.RunStore_GetSessionSnapshot_FullMethodName {
			calls.Add(1)
			return status.Error(codes.Internal, "boom")
		}
		return handler(srv, ss)
	}
	l := bufconn.Listen(1 << 20)
	s := grpc.NewServer(grpc.StreamInterceptor(interceptor))
	runstorepb.RegisterRunStoreServer(s, runstore.NewServer(base, base))
	go func() { _ = s.Serve(l) }()
	t.Cleanup(s.Stop)

	client := runstore.NewGRPCClient(dialSwappable(t, l))

	start := time.Now()
	_, err := client.GetSessionSnapshot(runDir)
	if status.Code(err) != codes.Internal {
		t.Fatalf("GetSessionSnapshot err = %v, want codes.Internal surfaced immediately", err)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("server calls = %d, want 1 (a non-Unavailable status must not retry)", n)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("non-Unavailable status took %s — must not ride the retry budget", elapsed)
	}
}

// syncBuffer is a bytes.Buffer safe for the concurrent writes a global slog
// sink receives while a test reads it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
