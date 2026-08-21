package runstore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/guettli/agentloop/internal/runstore/runstorepb"
)

// chunkBytes is the payload size the client streams snapshots in.
const chunkBytes = 1 << 20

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
	rep, err := g.c.PutPrompt(context.Background(), &runstorepb.PutBytesRequest{Ref: ref, Data: []byte(content)})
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
	rep, err := g.c.PutConfig(context.Background(), &runstorepb.PutBytesRequest{Ref: ref, Data: data})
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
	rep, err := g.c.GetPrompt(context.Background(), ref)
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
	rep, err := g.c.GetConfig(context.Background(), ref)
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
	rep, err := g.c.GetOutput(context.Background(), ref)
	if err != nil {
		return nil, notFound(err)
	}
	return rep.GetData(), nil
}

func (g *grpcClient) OutputWriter(runDir string) (io.WriteCloser, error) {
	return g.openWriter(runDir, func(ctx context.Context) (chunkStream, error) { return g.c.PutOutput(ctx) })
}

func (g *grpcClient) StderrWriter(runDir string) (io.WriteCloser, error) {
	return g.openWriter(runDir, func(ctx context.Context) (chunkStream, error) { return g.c.PutStderr(ctx) })
}

// openWriter starts a client-streaming Put and returns an io.WriteCloser. It
// sends an opening chunk with the ref and no data so the server truncates the
// target immediately (matching os.Create), even when nothing is written.
func (g *grpcClient) openWriter(runDir string, open func(context.Context) (chunkStream, error)) (io.WriteCloser, error) {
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
	return &streamWriter{stream: stream, ref: ref}, nil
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

func (g *grpcClient) GetSessionSnapshot(runDir string) (io.ReadCloser, error) {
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

// GetCredential streams the leader's fleet-global Claude credential archive. The
// server always sends a valid (possibly empty) tar.gz, so there is no not-found
// case: an unauthenticated leader simply yields an empty archive.
func (g *grpcClient) GetCredential() (io.ReadCloser, error) {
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

// streamWriter adapts a client-streaming Put into an io.WriteCloser.
type streamWriter struct {
	stream chunkStream
	ref    *runstorepb.RunRef
}

func (w *streamWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := w.stream.Send(&runstorepb.WriteChunk{Ref: w.ref, Data: p}); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (w *streamWriter) Close() error {
	_, err := w.stream.CloseAndRecv()
	return err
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
