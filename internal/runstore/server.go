package runstore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"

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
}

// NewServer returns a RunStore server whose per-run files live under
// base/<RunRef.Path> and whose global Claude credential lives under
// credentialHome (empty disables the credential RPCs).
func NewServer(base, credentialHome string) *Server {
	return &Server{base: base, credentialHome: credentialHome}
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
	return s.recvWrite(stream, func(dir string) (io.WriteCloser, error) { return s.fs.OutputWriter(dir) })
}

func (s *Server) PutStderr(stream grpc.ClientStreamingServer[runstorepb.WriteChunk, runstorepb.Ack]) error {
	return s.recvWrite(stream, func(dir string) (io.WriteCloser, error) { return s.fs.StderrWriter(dir) })
}

// recvWrite drains a WriteChunk client-stream into the file the opener returns.
// The first message carries the ref and (per the client) no data; the writer is
// opened then — os.Create truncates — so an empty stream still truncates.
func (s *Server) recvWrite(stream grpc.ClientStreamingServer[runstorepb.WriteChunk, runstorepb.Ack],
	open func(dir string) (io.WriteCloser, error)) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	dir := s.runDir(first.GetRef())
	if err := ensureDir(dir); err != nil {
		return err
	}
	w, err := open(dir)
	if err != nil {
		return err
	}
	if _, err := w.Write(first.GetData()); err != nil {
		_ = w.Close()
		return err
	}
	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			if err := w.Close(); err != nil {
				return err
			}
			return stream.SendAndClose(&runstorepb.Ack{})
		}
		if err != nil {
			_ = w.Close()
			return err
		}
		if _, err := w.Write(msg.GetData()); err != nil {
			_ = w.Close()
			return err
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
func (s *Server) PutCredential(stream grpc.ClientStreamingServer[runstorepb.CredentialChunk, runstorepb.Ack]) error {
	if s.credentialHome == "" {
		return status.Error(codes.FailedPrecondition, "runstore: credential home not configured")
	}
	r := &credentialRecvReader{stream: stream}
	s.credMu.Lock()
	err := sessionsnap.Unpack(r, s.credentialHome)
	s.credMu.Unlock()
	if err != nil {
		return err
	}
	return stream.SendAndClose(&runstorepb.Ack{})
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
func Serve(lis net.Listener, base, credentialHome, token string) error {
	srv := grpc.NewServer(
		grpc.MaxRecvMsgSize(maxMsgBytes),
		grpc.MaxSendMsgSize(maxMsgBytes),
		grpc.UnaryInterceptor(authUnary(token)),
		grpc.StreamInterceptor(authStream(token)),
	)
	runstorepb.RegisterRunStoreServer(srv, NewServer(base, credentialHome))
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
