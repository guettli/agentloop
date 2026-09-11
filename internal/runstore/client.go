package runstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/guettli/agentloop/internal/runstore/runstorepb"
)

// chunkBytes is the payload size the client streams snapshots in.
const chunkBytes = 1 << 20

// unaryCallTimeout bounds a single unary runstore RPC. The channel's
// WaitForReady (see backend.New) parks a call landing in a runstore-restart
// window on the recovering channel; this timeout ensures a *permanently*
// unreachable runstore — notably one that is hard-down at worker startup —
// still fails within a preflight-sized window, preserving the worker's fast
// preflight exit instead of parking until the Job's activeDeadlineSeconds. It
// is sized to comfortably ride a daemon rollout (seconds) yet fail fast on a
// real outage. Streaming RPCs are excluded: the long-lived output/stderr
// writers get in-band reconnect instead (see streamWriter), and the one-shot
// snapshot/credential reads run only after a unary call has already proven the
// runstore reachable.
const unaryCallTimeout = 60 * time.Second

func unaryCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), unaryCallTimeout)
}

// streamReplayCap bounds the per-stream replay buffer (see streamWriter) so a
// runaway agent's output can't exhaust worker memory. Beyond it, reconnect is
// disabled and a mid-run runstore restart fails the run as before.
const streamReplayCap = 32 << 20

// streamRetryBudget bounds how long a streamWriter re-establishes a torn-down
// output/stderr stream across a runstore restart before giving up.
const streamRetryBudget = 3 * time.Minute

// streamRetryBackoff paces streamWriter reconnect attempts.
const streamRetryBackoff = 500 * time.Millisecond

// restoreDownload fully reads a restore-path server stream into memory, re-fetching
// the whole archive from scratch when the runstore connection is torn mid-download.
//
// The output/stderr WRITE path already rides out a runstore restart by reconnecting
// and replaying its buffer (streamWriter, issue #1228); the restore READ path had no
// such cover, so a daemon rollout that severs an in-flight download (the runstore
// server is co-located in the daemon Pod — issue #1282) crashed the worker with
// "connection reset by peer" mid restoreCredential/restoreEnv and, after two
// crashes, escalated a healthy issue to NeedSupervisor (issue #754).
//
// A torn server stream cannot be resumed at an offset (the runstore RPCs are not
// ranged), so recovery re-fetches from the start. That is only safe if nothing has
// been committed yet, hence the full buffer: the caller unpacks to disk, but only
// after the complete archive is in hand. The reads are idempotent snapshots on the
// PVC-backed store, so a fresh fetch after the channel's WaitForReady reconnect
// yields the same bytes. Only codes.Unavailable — the connection-lost / server-
// restarting class — is retried, within the same window streamWriter uses; a real
// os.ErrNotExist (missing snapshot) or any other status surfaces immediately rather
// than burning the budget. label tags the diagnostics ("credential"/"session snapshot").
func restoreDownload(label string, open func() (io.ReadCloser, error)) (_ io.ReadCloser, err error) {
	// Spill to a temp file, not memory: a session snapshot carries the
	// gzipped acpx transcript plus up to envsnap.DefaultMaxCodeBytes of code
	// delta, and the WRITE path caps its own in-memory replay at
	// streamReplayCap precisely so a worker cannot OOM on it. io.Copy streams
	// at O(chunk), so the restore holds only the constant copy buffer in
	// memory while the archive lands on disk (the same disk the caller then
	// unpacks it onto). An OOM here would just re-crash the worker — the very
	// escalation this change removes.
	f, err := os.CreateTemp("", "runstore-restore-*")
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()

	start := time.Now()
	deadline := start.Add(streamRetryBudget)
	attempts := 0
	var lastErr error
	for {
		attempts++
		// Reset the file so a retry re-fetches from the start rather than
		// appending to a partial download.
		if _, serr := f.Seek(0, io.SeekStart); serr != nil {
			return nil, serr
		}
		if terr := f.Truncate(0); terr != nil {
			return nil, terr
		}
		rc, oerr := open()
		derr := oerr
		var n int64
		if oerr == nil {
			n, derr = io.Copy(f, rc)
			_ = rc.Close()
		}
		if derr == nil {
			if _, serr := f.Seek(0, io.SeekStart); serr != nil {
				return nil, serr
			}
			if attempts > 1 {
				slog.Warn("runstore restore download recovered after a restart",
					"stream", label, "attempts", attempts,
					"bytes", n, "elapsed_ms", time.Since(start).Milliseconds())
			}
			keep = true
			return &tempFileReader{f: f}, nil
		}
		// A missing snapshot is a normal outcome (restoreEnv treats it as "no
		// prior session"), not a transient fault — surface it without retrying.
		if errors.Is(derr, os.ErrNotExist) {
			return nil, derr
		}
		// Retry only the connection-lost class (codes.Unavailable) — the
		// signature a severed runstore stream reports ("connection reset by
		// peer"), the exact #754 error. A different status (a genuine server
		// fault, an InvalidArgument, or the codes.Internal some RST_STREAM
		// teardowns surface as) is not something a reconnect fixes, so fail
		// now rather than burning the whole budget on it.
		if status.Code(derr) != codes.Unavailable {
			return nil, derr
		}
		lastErr = derr
		if time.Now().After(deadline) {
			slog.Error("runstore restore download gave up after the retry budget",
				"stream", label, "attempts", attempts,
				"elapsed_ms", time.Since(start).Milliseconds(), "err", lastErr)
			return nil, lastErr
		}
		slog.Warn("runstore restore download lost; retrying to ride out a restart",
			"stream", label, "attempt", attempts, "err", derr)
		time.Sleep(streamRetryBackoff)
	}
}

// tempFileReader hands the buffered restore archive to the caller and removes
// the backing temp file when the caller closes it, so the spill is cleaned up
// whether or not the unpack succeeds.
type tempFileReader struct{ f *os.File }

func (t *tempFileReader) Read(p []byte) (int, error) { return t.f.Read(p) }

func (t *tempFileReader) Close() error {
	err := t.f.Close()
	if rerr := os.Remove(t.f.Name()); err == nil {
		err = rerr
	}
	return err
}

// grpcClient implements RunStore by forwarding each call to the leader-hosted
// RunStore server. The runDir the interface is called with is parsed into a
// RunRef for the wire; the server maps it back onto its PVC.
type grpcClient struct {
	c runstorepb.RunStoreClient
}

var _ RunStore = (*grpcClient)(nil)

func pbRef(runDir string) (*runstorepb.RunRef, error) {
	r, err := ParseRunDir(runDir)
	if err != nil {
		return nil, err
	}
	return &runstorepb.RunRef{Loop: r.Loop, Issue: int64(r.Issue), RunTs: r.RunTS}, nil
}

// notFound maps the server's NOT_FOUND (a missing file) back to os.ErrNotExist
// so callers see identical semantics across backends.
func notFound(err error) error {
	if status.Code(err) == codes.NotFound {
		return os.ErrNotExist
	}
	return err
}

func (g *grpcClient) PutPrompt(runDir, content string) (string, error) {
	ref, err := pbRef(runDir)
	if err != nil {
		return "", err
	}
	ctx, cancel := unaryCtx()
	defer cancel()
	rep, err := g.c.PutPrompt(ctx, &runstorepb.PutBytesRequest{Ref: ref, Data: []byte(content)})
	if err != nil {
		return "", err
	}
	return rep.GetPath(), nil
}

func (g *grpcClient) PutConfig(runDir string, data []byte) (string, error) {
	ref, err := pbRef(runDir)
	if err != nil {
		return "", err
	}
	ctx, cancel := unaryCtx()
	defer cancel()
	rep, err := g.c.PutConfig(ctx, &runstorepb.PutBytesRequest{Ref: ref, Data: data})
	if err != nil {
		return "", err
	}
	return rep.GetPath(), nil
}

func (g *grpcClient) GetPrompt(runDir string) ([]byte, error) {
	ref, err := pbRef(runDir)
	if err != nil {
		return nil, err
	}
	ctx, cancel := unaryCtx()
	defer cancel()
	rep, err := g.c.GetPrompt(ctx, ref)
	if err != nil {
		return nil, notFound(err)
	}
	return rep.GetData(), nil
}

func (g *grpcClient) GetConfig(runDir string) ([]byte, error) {
	ref, err := pbRef(runDir)
	if err != nil {
		return nil, err
	}
	ctx, cancel := unaryCtx()
	defer cancel()
	rep, err := g.c.GetConfig(ctx, ref)
	if err != nil {
		return nil, notFound(err)
	}
	return rep.GetData(), nil
}

func (g *grpcClient) GetOutput(runDir string) ([]byte, error) {
	ref, err := pbRef(runDir)
	if err != nil {
		return nil, err
	}
	ctx, cancel := unaryCtx()
	defer cancel()
	rep, err := g.c.GetOutput(ctx, ref)
	if err != nil {
		return nil, notFound(err)
	}
	return rep.GetData(), nil
}

func (g *grpcClient) OutputWriter(runDir string) (io.WriteCloser, error) {
	return g.openWriter(runDir, "output", func(ctx context.Context) (chunkStream, error) { return g.c.PutOutput(ctx) })
}

func (g *grpcClient) StderrWriter(runDir string) (io.WriteCloser, error) {
	return g.openWriter(runDir, "stderr", func(ctx context.Context) (chunkStream, error) { return g.c.PutStderr(ctx) })
}

// openWriter starts a client-streaming Put and returns an io.WriteCloser. It
// sends an opening chunk with the ref and no data so the server truncates the
// target immediately (matching os.Create), even when nothing is written. label
// ("output"/"stderr") tags the reconnect diagnostics.
func (g *grpcClient) openWriter(runDir, label string, open func(context.Context) (chunkStream, error)) (io.WriteCloser, error) {
	ref, err := pbRef(runDir)
	if err != nil {
		return nil, err
	}
	stream, err := open(context.Background())
	if err != nil {
		return nil, err
	}
	if err := stream.Send(&runstorepb.WriteChunk{Ref: ref}); err != nil {
		_, _ = stream.CloseAndRecv()
		return nil, err
	}
	return &streamWriter{open: open, stream: stream, ref: ref, label: label}, nil
}

func (g *grpcClient) PutSessionSnapshot(runDir string, r io.Reader) error {
	ref, err := pbRef(runDir)
	if err != nil {
		return err
	}
	stream, err := g.c.PutSessionSnapshot(context.Background())
	if err != nil {
		return err
	}
	// Opening chunk carries ref so the server creates the file even for an
	// empty snapshot.
	if err := stream.Send(&runstorepb.SnapshotChunk{Ref: ref}); err != nil {
		_, _ = stream.CloseAndRecv()
		return err
	}
	buf := make([]byte, chunkBytes)
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if err := stream.Send(&runstorepb.SnapshotChunk{Ref: ref, Data: buf[:n]}); err != nil {
				_, _ = stream.CloseAndRecv()
				return err
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			_, _ = stream.CloseAndRecv()
			return rerr
		}
	}
	_, err = stream.CloseAndRecv()
	return err
}

// GetSessionSnapshot streams the run's stored session snapshot, riding out a
// runstore restart mid-download (see restoreDownload). os.ErrNotExist for a
// missing snapshot is preserved and never retried.
func (g *grpcClient) GetSessionSnapshot(runDir string) (io.ReadCloser, error) {
	return restoreDownload("session snapshot", func() (io.ReadCloser, error) {
		return g.getSessionSnapshotOnce(runDir)
	})
}

func (g *grpcClient) getSessionSnapshotOnce(runDir string) (io.ReadCloser, error) {
	ref, err := pbRef(runDir)
	if err != nil {
		return nil, err
	}
	stream, err := g.c.GetSessionSnapshot(context.Background(), ref)
	if err != nil {
		return nil, err
	}
	// Peek the first Recv so a missing snapshot surfaces as os.ErrNotExist here
	// (like os.Open), not on the first Read.
	first, err := stream.Recv()
	if err != nil {
		return nil, notFound(err)
	}
	return &snapshotReader{stream: stream, buf: first.GetData()}, nil
}

// GetCredential streams the leader's fleet-global Claude credential archive,
// riding out a runstore restart mid-download (see restoreDownload). The server
// always sends a valid (possibly empty) tar.gz, so there is no not-found case:
// an unauthenticated leader simply yields an empty archive.
func (g *grpcClient) GetCredential() (io.ReadCloser, error) {
	return restoreDownload("credential", g.getCredentialOnce)
}

func (g *grpcClient) getCredentialOnce() (io.ReadCloser, error) {
	stream, err := g.c.GetCredential(context.Background(), &runstorepb.GetCredentialRequest{})
	if err != nil {
		return nil, err
	}
	first, err := stream.Recv()
	if errors.Is(err, io.EOF) {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	if err != nil {
		return nil, err
	}
	return &credentialReader{stream: stream, buf: first.GetData()}, nil
}

// PutCredential streams a Claude credential archive back to the leader, which
// overwrites its durable copy — this is how a worker's in-run OAuth refresh
// persists off the ephemeral Pod.
func (g *grpcClient) PutCredential(r io.Reader) error {
	stream, err := g.c.PutCredential(context.Background())
	if err != nil {
		return err
	}
	buf := make([]byte, chunkBytes)
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if err := stream.Send(&runstorepb.CredentialChunk{Data: buf[:n]}); err != nil {
				_, _ = stream.CloseAndRecv()
				return err
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			_, _ = stream.CloseAndRecv()
			return rerr
		}
	}
	_, err = stream.CloseAndRecv()
	return err
}

// credentialReader adapts the CredentialChunk server stream into an io.Reader.
type credentialReader struct {
	stream interface {
		Recv() (*runstorepb.CredentialChunk, error)
	}
	buf []byte
	eof bool
}

func (r *credentialReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 && !r.eof {
		msg, err := r.stream.Recv()
		if errors.Is(err, io.EOF) {
			r.eof = true
			break
		}
		if err != nil {
			return 0, err
		}
		r.buf = msg.GetData()
	}
	if len(r.buf) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

func (r *credentialReader) Close() error { return nil }

// chunkStream is the subset of the generated WriteChunk client stream the
// writer uses.
type chunkStream interface {
	Send(*runstorepb.WriteChunk) error
	CloseAndRecv() (*runstorepb.Ack, error)
}

// streamWriter adapts a client-streaming Put into an io.WriteCloser that
// survives a runstore restart. The worker wires this to the agent's live
// stdout/stderr for the whole run (agent.Run), so unlike a unary call it cannot
// rely on WaitForReady: WaitForReady re-establishes a *new* call on a recovering
// channel but does nothing for a stream whose transport was already torn down by
// a daemon rollout (#1228 root cause A). So the writer buffers everything written
// and, on a Send/CloseAndRecv transport error, reopens the stream and replays the
// buffer — the server truncates on the opening ref chunk (os.Create), so the
// replay reproduces the exact byte stream. Write therefore absorbs a transient
// restart in-band and never surfaces the error to exec's stdout copier (which
// would kill the run). Buffering is capped (streamReplayCap); past the cap
// reconnect is disabled and a mid-run restart fails as it did before.
type streamWriter struct {
	open     func(context.Context) (chunkStream, error)
	stream   chunkStream
	ref      *runstorepb.RunRef
	label    string // "output"/"stderr", for reconnect diagnostics
	buf      []byte // everything written so far, for replay after a reconnect
	noReplay bool   // set once buf exceeds streamReplayCap: reconnect disabled
}

// logArgs returns the correlation fields shared by this writer's reconnect logs.
func (w *streamWriter) logArgs() []any {
	return []any{
		"stream", w.label,
		"loop", w.ref.GetLoop(),
		"issue", w.ref.GetIssue(),
		"run_ts", w.ref.GetRunTs(),
	}
}

func (w *streamWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	// Record for replay before sending, so a Send that fails is still covered by
	// the reconnect below (which replays the whole buffer, p included).
	if !w.noReplay {
		if len(w.buf)+len(p) > streamReplayCap {
			w.noReplay = true // too large to hold; keep streaming, lose resilience
			w.buf = nil
		} else {
			w.buf = append(w.buf, p...)
		}
	}
	if err := w.stream.Send(&runstorepb.WriteChunk{Ref: w.ref, Data: p}); err != nil {
		if rerr := w.reconnect(); rerr != nil {
			return 0, err // original send error; reconnect couldn't recover
		}
		return len(p), nil // replayed as part of the buffer
	}
	return len(p), nil
}

func (w *streamWriter) Close() error {
	_, err := w.stream.CloseAndRecv()
	if err == nil {
		return nil
	}
	if rerr := w.reconnect(); rerr != nil {
		return err
	}
	_, err = w.stream.CloseAndRecv()
	return err
}

// reconnect re-establishes a torn-down stream and replays the buffer so the
// server's file (truncated on the opening ref chunk) again holds every byte
// written so far. It retries within streamRetryBudget, letting the channel's
// WaitForReady park each reopen until the replacement runstore is up.
func (w *streamWriter) reconnect() error {
	if w.noReplay {
		slog.Error("runstore stream lost after exceeding the replay cap; run output truncated",
			append(w.logArgs(), "cap_bytes", streamReplayCap)...)
		return fmt.Errorf("runstore: output stream lost and exceeded %d-byte replay cap", streamReplayCap)
	}
	start := time.Now()
	slog.Warn("runstore stream lost; reconnecting to ride out the restart",
		append(w.logArgs(), "buffered_bytes", len(w.buf))...)
	deadline := start.Add(streamRetryBudget)
	var lastErr error
	attempts := 0
	for {
		attempts++
		s, err := w.open(context.Background())
		if err == nil {
			if err = w.replayInto(s); err == nil {
				w.stream = s
				slog.Warn("runstore stream reconnected; replayed buffered output",
					append(w.logArgs(),
						"replayed_bytes", len(w.buf),
						"attempts", attempts,
						"elapsed_ms", time.Since(start).Milliseconds())...)
				return nil
			}
			_, _ = s.CloseAndRecv()
		}
		lastErr = err
		if time.Now().After(deadline) {
			slog.Error("runstore stream reconnect gave up after the retry budget",
				append(w.logArgs(),
					"attempts", attempts,
					"elapsed_ms", time.Since(start).Milliseconds(),
					"err", lastErr)...)
			return lastErr
		}
		time.Sleep(streamRetryBackoff)
	}
}

// replayInto opens a fresh stream with the ref chunk (truncating the server
// file) and re-sends the whole buffer in chunkBytes-sized writes.
func (w *streamWriter) replayInto(s chunkStream) error {
	if err := s.Send(&runstorepb.WriteChunk{Ref: w.ref}); err != nil {
		return err
	}
	for off := 0; off < len(w.buf); off += chunkBytes {
		end := off + chunkBytes
		if end > len(w.buf) {
			end = len(w.buf)
		}
		if err := s.Send(&runstorepb.WriteChunk{Ref: w.ref, Data: w.buf[off:end]}); err != nil {
			return err
		}
	}
	return nil
}

// snapshotReader adapts a server-streaming snapshot into an io.ReadCloser.
type snapshotReader struct {
	stream interface {
		Recv() (*runstorepb.SnapshotChunk, error)
	}
	buf []byte
	eof bool
}

func (r *snapshotReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 && !r.eof {
		msg, err := r.stream.Recv()
		if errors.Is(err, io.EOF) {
			r.eof = true
			break
		}
		if err != nil {
			return 0, err
		}
		r.buf = msg.GetData()
	}
	if len(r.buf) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

func (r *snapshotReader) Close() error { return nil }
