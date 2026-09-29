package runstore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/guettli/agentloop/internal/runstore/runstorepb"
	"github.com/guettli/agentloop/internal/sessionsnap"
)

// Server is the leader-hosted RunStore service. It delegates every call to the
// filesystem backend rooted at base — the same PVC the leader stages inputs and
// reads outputs on — so the worker's gRPC calls land on exactly the files the
// leader's own FS access sees.
type Server struct {
	runstorepb.UnimplementedRunStoreServer
	base string
	fs   FS
	// credentialHome is the leader's $HOME, under which the fleet-global Claude
	// credential (CredentialEntries) lives. Empty disables the credential RPCs.
	credentialHome string
	// credMu serialises credential reads/writes so a worker's PutCredential
	// cannot interleave with another worker's read of the same files.
	credMu sync.Mutex
	// onOutputClosed, when set, is invoked once a worker's output stream is
	// fully received (PutOutput reaches EOF) — i.e. the agent has finished
	// writing its output.json. It carries the run's RunRef so the leader can
	// wake the owning loop to finalize promptly instead of on the next periodic
	// tick (issue #1295). It runs on the gRPC handler goroutine, so it MUST NOT
	// block; the daemon's callback only records a hint and does a non-blocking
	// tick enqueue.
	onOutputClosed func(RunRef)
}

// NewServer returns a RunStore server whose per-run files live under
// base/<RunRef.Path> and whose global Claude credential lives under
// credentialHome (empty disables the credential RPCs). Options tune optional
// behaviour such as the output-close callback.
func NewServer(base, credentialHome string, opts ...ServerOption) *Server {
	s := &Server{base: base, credentialHome: credentialHome}
	for _, o := range opts {
		o(s)
	}
	return s
}

// ServerOption configures an optional Server behaviour.
type ServerOption func(*Server)

// WithOutputClosed sets the callback invoked when a worker's output stream is
// fully received (see Server.onOutputClosed). A nil fn is a no-op.
func WithOutputClosed(fn func(RunRef)) ServerOption {
	return func(s *Server) { s.onOutputClosed = fn }
}

func (s *Server) runDir(ref *runstorepb.RunRef) string {
	r := RunRef{Loop: ref.GetLoop(), Issue: int(ref.GetIssue()), RunTS: ref.GetRunTs()}
	return filepath.Join(s.base, r.Path())
}

// ensureDir creates the run directory so the first write into it succeeds; the
// leader normally creates it via meta.Store.CreateRun, but a PV-free worker's
// Put may be the first writer.
func ensureDir(dir string) error { return os.MkdirAll(dir, 0o755) }

func toStatus(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return status.Error(codes.NotFound, err.Error())
	}
	return err
}

func (s *Server) PutPrompt(_ context.Context, req *runstorepb.PutBytesRequest) (*runstorepb.PutBytesReply, error) {
	dir := s.runDir(req.GetRef())
	if err := ensureDir(dir); err != nil {
		return nil, err
	}
	path, err := s.fs.PutPrompt(dir, string(req.GetData()))
	if err != nil {
		return nil, err
	}
	return &runstorepb.PutBytesReply{Path: path}, nil
}

func (s *Server) PutConfig(_ context.Context, req *runstorepb.PutBytesRequest) (*runstorepb.PutBytesReply, error) {
	dir := s.runDir(req.GetRef())
	if err := ensureDir(dir); err != nil {
		return nil, err
	}
	path, err := s.fs.PutConfig(dir, req.GetData())
	if err != nil {
		return nil, err
	}
	return &runstorepb.PutBytesReply{Path: path}, nil
}

func (s *Server) GetPrompt(_ context.Context, ref *runstorepb.RunRef) (*runstorepb.GetBytesReply, error) {
	data, err := s.fs.GetPrompt(s.runDir(ref))
	if err != nil {
		return nil, toStatus(err)
	}
	return &runstorepb.GetBytesReply{Data: data}, nil
}

func (s *Server) GetConfig(_ context.Context, ref *runstorepb.RunRef) (*runstorepb.GetBytesReply, error) {
	data, err := s.fs.GetConfig(s.runDir(ref))
	if err != nil {
		return nil, toStatus(err)
	}
	return &runstorepb.GetBytesReply{Data: data}, nil
}

func (s *Server) GetOutput(_ context.Context, ref *runstorepb.RunRef) (*runstorepb.GetBytesReply, error) {
	data, err := s.fs.GetOutput(s.runDir(ref))
	if err != nil {
		return nil, toStatus(err)
	}
	return &runstorepb.GetBytesReply{Data: data}, nil
}

func (s *Server) PutOutput(stream grpc.ClientStreamingServer[runstorepb.WriteChunk, runstorepb.Ack]) error {
	ref, err := s.recvWrite(stream, func(dir string) (io.WriteCloser, error) { return s.fs.OutputWriter(dir) })
	if err != nil {
		return err
	}
	// The output stream closed cleanly: the agent has finished writing
	// output.json. Wake the owning loop so it can finalize now (issue #1295).
	if s.onOutputClosed != nil && ref != nil {
		s.onOutputClosed(RunRef{Loop: ref.GetLoop(), Issue: int(ref.GetIssue()), RunTS: ref.GetRunTs()})
	}
	return nil
}

func (s *Server) PutStderr(stream grpc.ClientStreamingServer[runstorepb.WriteChunk, runstorepb.Ack]) error {
	_, err := s.recvWrite(stream, func(dir string) (io.WriteCloser, error) { return s.fs.StderrWriter(dir) })
	return err
}

// recvWrite drains a WriteChunk client-stream into the file the opener returns.
// The first message carries the ref and (per the client) no data; the writer is
// opened then — os.Create truncates — so an empty stream still truncates. It
// returns the run's ref (from the first message) on a clean close so the caller
// can act on completion.
func (s *Server) recvWrite(stream grpc.ClientStreamingServer[runstorepb.WriteChunk, runstorepb.Ack],
	open func(dir string) (io.WriteCloser, error)) (*runstorepb.RunRef, error) {
	first, err := stream.Recv()
	if err != nil {
		return nil, err
	}
	ref := first.GetRef()
	dir := s.runDir(ref)
	if err := ensureDir(dir); err != nil {
		return nil, err
	}
	w, err := open(dir)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(first.GetData()); err != nil {
		_ = w.Close()
		return nil, err
	}
	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			if err := w.Close(); err != nil {
				return nil, err
			}
			return ref, stream.SendAndClose(&runstorepb.Ack{})
		}
		if err != nil {
			_ = w.Close()
			return nil, err
		}
		if _, err := w.Write(msg.GetData()); err != nil {
			_ = w.Close()
			return nil, err
		}
	}
}

func (s *Server) PutSessionSnapshot(stream grpc.ClientStreamingServer[runstorepb.SnapshotChunk, runstorepb.Ack]) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	dir := s.runDir(first.GetRef())
	if err := ensureDir(dir); err != nil {
		return err
	}
	r := &snapshotRecvReader{stream: stream, buf: first.GetData()}
	if err := s.fs.PutSessionSnapshot(dir, r); err != nil {
		return err
	}
	return stream.SendAndClose(&runstorepb.Ack{})
}

func (s *Server) GetSessionSnapshot(ref *runstorepb.RunRef, stream grpc.ServerStreamingServer[runstorepb.SnapshotChunk]) error {
	rc, err := s.fs.GetSessionSnapshot(s.runDir(ref))
	if err != nil {
		return toStatus(err)
	}
	defer func() { _ = rc.Close() }()
	buf := make([]byte, chunkBytes)
	for {
		n, rerr := rc.Read(buf)
		if n > 0 {
			if err := stream.Send(&runstorepb.SnapshotChunk{Data: buf[:n]}); err != nil {
				return err
			}
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

// PutCredential unpacks a worker's credential archive over the leader's durable
// $HOME copy — how an in-run OAuth refresh persists. Serialised so concurrent
// pushes cannot interleave writes to .credentials.json.
//
// The push is accepted only when it is strictly NEWER than what the leader
// already holds (CredentialFreshness). Without that, the last push to arrive
// won regardless of age: a long run finishing late overwrites the credential a
// shorter, later run already refreshed, and because a refresh may rotate the
// refreshToken, the replayed copy can carry one the rotation invalidated —
// costing the whole fleet its login until a human reconnects (issue #1419).
//
// This became the normal wake-up pattern rather than a rarity once #1417 let an
// expired accessToken through: several workers dispatched after an idle period
// now each restore the same lapsed credential and each refresh it concurrently.
//
// A stale push is a success, not an error: the worker did nothing wrong, its run
// is finished, and failing the RPC would only turn a healthy no-op into a run
// failure. The archive is buffered and unpacked to a temp dir first so the
// comparison happens before anything touches the leader's copy — the credential
// is small (GetCredential already buffers it whole for the same reason).
func (s *Server) PutCredential(stream grpc.ClientStreamingServer[runstorepb.CredentialChunk, runstorepb.Ack]) error {
	if s.credentialHome == "" {
		return status.Error(codes.FailedPrecondition, "runstore: credential home not configured")
	}
	// Bounded: this is worker-supplied data the leader does not control, and the
	// leader is a single-replica Deployment, so an oversized push must not be
	// able to OOM it and take the fleet down with it. (GetCredential buffers
	// whole too, but that is the leader's OWN tree.) The archive is a handful of
	// small JSON files; a stray directory once made this tree ~1700 files, which
	// is exactly the shape this cap is for. Fail loudly rather than truncating.
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, io.LimitReader(&credentialRecvReader{stream: stream}, maxCredentialArchiveBytes+1)); err != nil {
		return err
	}
	if buf.Len() > maxCredentialArchiveBytes {
		return status.Errorf(codes.InvalidArgument,
			"runstore: credential archive exceeds %d bytes; refusing to buffer it", maxCredentialArchiveBytes)
	}

	// Stage beside the leader's $HOME, not in /tmp: the credential is plaintext,
	// so it stays on the same PVC that already holds it rather than touching the
	// node's ephemeral storage, and this keeps working if the container ever gets
	// a read-only root filesystem.
	staging, err := os.MkdirTemp(filepath.Dir(s.credentialHome), ".agentloop-credential-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(staging) }()
	if err := sessionsnap.Unpack(bytes.NewReader(buf.Bytes()), staging); err != nil {
		return err
	}

	promoted, incoming, current, err := s.promoteCredential(staging, buf.Bytes())
	if err != nil {
		return err
	}
	if promoted {
		slog.Info("credential refreshed by a worker push",
			"component", "runstore", "subsystem", "credential",
			"expires_at_ms", incoming, "prior_expires_at_ms", current)
	}
	return stream.SendAndClose(&runstorepb.Ack{})
}

// maxCredentialArchiveBytes caps a single credential push. Generous for a few
// JSON files, small enough that concurrent pushes cannot exhaust the leader.
const maxCredentialArchiveBytes = 8 << 20

// promoteCredential decides under credMu whether the staged archive supersedes
// the leader's copy, and unpacks it when it does. It returns the decision and
// both expiries for the caller to log — the Ack is deliberately sent OUTSIDE the
// lock, because credMu also gates GetCredential (every worker's run start) and a
// stalled client must not be able to hold it through a network write.
func (s *Server) promoteCredential(staging string, archive []byte) (promoted bool, incoming, current int64, err error) {
	s.credMu.Lock()
	defer s.credMu.Unlock()

	now := time.Now()
	incoming, incomingOK := CredentialFreshness(staging, now)
	current, currentOK := CredentialFreshness(s.credentialHome, now)
	if !incomingOK {
		// Nothing readable to promote. Never let that clobber a good copy — an
		// empty or half-written archive is exactly how the leader would end up
		// with the unusable "expiresAt:0" state (#1423).
		slog.Warn("ignoring a credential push with no readable expiry",
			"component", "runstore", "subsystem", "credential", "leader_expires_at_ms", current)
		return false, incoming, current, nil
	}
	if currentOK && incoming == current {
		// The common case by far, not an anomaly: the accessToken lives ~8h
		// while runs take minutes, so most runs never refresh and push back
		// exactly what they pulled. Logging this at Info would fire on nearly
		// every run and bury the genuinely interesting out-of-order case below.
		slog.Debug("credential push unchanged, nothing to promote",
			"component", "runstore", "subsystem", "credential", "expires_at_ms", incoming)
		return false, incoming, current, nil
	}
	if currentOK && incoming < current {
		// The #1419 case: an out-of-order replay. Rare and worth seeing.
		slog.Warn("ignoring a stale credential push; the leader already holds a newer credential",
			"component", "runstore", "subsystem", "credential",
			"incoming_expires_at_ms", incoming, "leader_expires_at_ms", current)
		return false, incoming, current, nil
	}
	if err := sessionsnap.Unpack(bytes.NewReader(archive), s.credentialHome); err != nil {
		return false, incoming, current, err
	}
	return true, incoming, current, nil
}

// GetCredential streams the leader's Claude credential archive. It packs into a
// buffer under the lock (the credential is small) and streams without holding
// it, so a slow client cannot block a concurrent PutCredential. An
// unauthenticated leader packs to a valid empty archive.
func (s *Server) GetCredential(_ *runstorepb.GetCredentialRequest, stream grpc.ServerStreamingServer[runstorepb.CredentialChunk]) error {
	if s.credentialHome == "" {
		return status.Error(codes.FailedPrecondition, "runstore: credential home not configured")
	}
	var buf bytes.Buffer
	s.credMu.Lock()
	err := sessionsnap.PackEntries(s.credentialHome, CredentialEntries, &buf)
	s.credMu.Unlock()
	if err != nil {
		return err
	}
	data := buf.Bytes()
	for len(data) > 0 {
		n := chunkBytes
		if n > len(data) {
			n = len(data)
		}
		if err := stream.Send(&runstorepb.CredentialChunk{Data: data[:n]}); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

// credentialRecvReader adapts the server's CredentialChunk client-stream into an
// io.Reader for sessionsnap.Unpack.
type credentialRecvReader struct {
	stream grpc.ClientStreamingServer[runstorepb.CredentialChunk, runstorepb.Ack]
	buf    []byte
	eof    bool
}

func (r *credentialRecvReader) Read(p []byte) (int, error) {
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

// snapshotRecvReader adapts the server's SnapshotChunk stream into an io.Reader
// for FS.PutSessionSnapshot. It yields the first message's data (usually empty,
// the opening chunk) then each subsequent chunk.
type snapshotRecvReader struct {
	stream grpc.ClientStreamingServer[runstorepb.SnapshotChunk, runstorepb.Ack]
	buf    []byte
	eof    bool
}

func (r *snapshotRecvReader) Read(p []byte) (int, error) {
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

// Serve registers a RunStore server backed by base (per-run files) and
// credentialHome (the global Claude credential) on lis and blocks until the
// listener errors or the server stops. token, when non-empty, is required as a
// bearer credential on every RPC. It is the leader daemon's entry point for the
// grpc backend.
func Serve(lis net.Listener, base, credentialHome, token string, opts ...ServerOption) error {
	srv := grpc.NewServer(
		grpc.MaxRecvMsgSize(maxMsgBytes),
		grpc.MaxSendMsgSize(maxMsgBytes),
		grpc.UnaryInterceptor(authUnary(token)),
		grpc.StreamInterceptor(authStream(token)),
	)
	runstorepb.RegisterRunStoreServer(srv, NewServer(base, credentialHome, opts...))
	return srv.Serve(lis)
}

func authUnary(token string) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if err := checkToken(ctx, token); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}

func authStream(token string) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if err := checkToken(ss.Context(), token); err != nil {
			return err
		}
		return handler(srv, ss)
	}
}
