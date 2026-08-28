package runstore_test

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials/insecure"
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
	var logs bytes.Buffer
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
		grpc.WithDefaultCallOptions(grpc.WaitForReady(true)),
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
