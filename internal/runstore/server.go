package runstore

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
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
	// fs holds the per-run files: FS, or Mirrored when the leader keeps a
	// durable copy in the run database (WithStore).
	fs RunStore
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

	// podAuth verifies the pod-bound worker tokens every RPC must carry (see
	// WithPodAuthenticator). Serve reads it.
	podAuth PodAuthenticator
	// noAuth turns authentication off. Only tests set it (WithoutAuth in
	// export_test.go); a real server always has podAuth.
	noAuth bool
	// noCredentialRPCs refuses GetCredential and PutCredential: every worker
	// uses the daemon's model proxy (#1585), so none needs the leader's
	// subscription credential, and none may read it.
	noCredentialRPCs bool

	// forgeTokens mints per-repo forge tokens for GetForgeToken; nil means
	// not configured.
	forgeTokens ForgeTokenFunc
}

// NewServer returns a RunStore server whose per-run files live under
// base/<RunRef.Path> and whose global Claude credential lives under
// credentialHome (empty disables the credential RPCs). Options tune optional
// behaviour such as the output-close callback.
func NewServer(base, credentialHome string, opts ...ServerOption) *Server {
	s := &Server{base: base, fs: FS{}, credentialHome: credentialHome}
	for _, o := range opts {
		o(s)
	}
	return s
}

// ServerOption configures an optional Server behaviour.
type ServerOption func(*Server)

// WithCredentialRPCs serves (true) or refuses (false) GetCredential and
// PutCredential. The daemon refuses them when every worker uses the model
// proxy (--model-proxy-worker-url, #1585).
func WithCredentialRPCs(on bool) ServerOption {
	return func(s *Server) { s.noCredentialRPCs = !on }
}

// ForgeTokenFunc returns a short-lived forge token for exactly the repository
// the calling Pod runs on, and when it expires. An error wrapping
// ErrForgeTokenRefused is permanent for this Pod (not installed, repo
// changed, not GitHub); any other error is worth a retry. Error text stays
// in the leader's log; the worker only gets a fixed message.
type ForgeTokenFunc func(ctx context.Context, caller PodCaller) (token string, expires time.Time, err error)

// ErrForgeTokenRefused marks a forge token request that retrying cannot fix.
var ErrForgeTokenRefused = errors.New("runstore: forge token refused")

// WithForgeTokens serves GetForgeToken with fn (issue #1623). Without it the
// RPC answers FAILED_PRECONDITION, and workers use their own forge token.
func WithForgeTokens(fn ForgeTokenFunc) ServerOption {
	return func(s *Server) { s.forgeTokens = fn }
}

// WithStore replaces the plain FS the server delegates the per-run files to,
// e.g. with a Mirrored store. It must address the same files under base.
func WithStore(rs RunStore) ServerOption {
	return func(s *Server) {
		if rs != nil {
			s.fs = rs
		}
	}
}

// WithOutputClosed sets the callback invoked when a worker's output stream is
// fully received (see Server.onOutputClosed). A nil fn is a no-op.
func WithOutputClosed(fn func(RunRef)) ServerOption {
	return func(s *Server) { s.onOutputClosed = fn }
}

// runDir maps ref onto its run directory under base. It refuses a ref that
// does not name exactly one run directory inside base (see RunRef.Validate),
// for every caller: a worker would otherwise reach other runs, and anyone
// holding a token could write outside the data directory.
func (s *Server) runDir(ref *runstorepb.RunRef) (string, error) {
	r := RunRef{Loop: ref.GetLoop(), Issue: int(ref.GetIssue()), RunTS: ref.GetRunTs()}
	if err := r.Validate(); err != nil {
		return "", status.Error(codes.InvalidArgument, err.Error())
	}
	dir := filepath.Join(s.base, r.Path())
	// Backstop: Validate already rules this out.
	if !strings.HasPrefix(dir, filepath.Clean(s.base)+string(filepath.Separator)) {
		return "", status.Errorf(codes.InvalidArgument, "runstore: run directory %q escapes the data directory", dir)
	}
	return dir, nil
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
	dir, err := s.runDir(req.GetRef())
	if err != nil {
		return nil, err
	}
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
	dir, err := s.runDir(req.GetRef())
	if err != nil {
		return nil, err
	}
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
	dir, err := s.runDir(ref)
	if err != nil {
		return nil, err
	}
	data, err := s.fs.GetPrompt(dir)
	if err != nil {
		return nil, toStatus(err)
	}
	return &runstorepb.GetBytesReply{Data: data}, nil
}

func (s *Server) GetConfig(_ context.Context, ref *runstorepb.RunRef) (*runstorepb.GetBytesReply, error) {
	dir, err := s.runDir(ref)
	if err != nil {
		return nil, err
	}
	data, err := s.fs.GetConfig(dir)
	if err != nil {
		return nil, toStatus(err)
	}
	return &runstorepb.GetBytesReply{Data: data}, nil
}

func (s *Server) GetOutput(_ context.Context, ref *runstorepb.RunRef) (*runstorepb.GetBytesReply, error) {
	dir, err := s.runDir(ref)
	if err != nil {
		return nil, err
	}
	data, err := s.fs.GetOutput(dir)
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
	dir, err := s.runDir(ref)
	if err != nil {
		return nil, err
	}
	if err := ensureDir(dir); err != nil {
		return nil, err
	}
	w, err := open(dir)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(first.GetData()); err != nil {
		abortWriter(w)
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
			abortWriter(w)
			return nil, err
		}
		if _, err := w.Write(msg.GetData()); err != nil {
			abortWriter(w)
			return nil, err
		}
	}
}

// abortWriter ends w after its stream broke off. A writer that tells a broken
// stream from a finished one (the Mirrored tee, so the durable copy stays
// marked incomplete) is aborted; any other is closed.
func abortWriter(w io.WriteCloser) {
	if a, ok := w.(interface{ Abort() }); ok {
		a.Abort()
		return
	}
	_ = w.Close()
}

func (s *Server) PutSessionSnapshot(stream grpc.ClientStreamingServer[runstorepb.SnapshotChunk, runstorepb.Ack]) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	dir, err := s.runDir(first.GetRef())
	if err != nil {
		return err
	}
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
	dir, err := s.runDir(ref)
	if err != nil {
		return err
	}
	rc, err := s.fs.GetSessionSnapshot(dir)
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
	if s.noCredentialRPCs {
		return errCredentialRPCsOff
	}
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

	// Stage beside the leader's $HOME, not in /tmp, so this keeps working if the
	// container ever gets a read-only root filesystem. Note that with $HOME a
	// PVC subPath mount (the shipped manifest) the staging dir is NOT on the PVC;
	// installCredentialFile therefore copies rather than renames from it.
	staging, err := os.MkdirTemp(filepath.Dir(s.credentialHome), ".agentloop-credential-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(staging) }()
	// A legitimate worker packs with sessionsnap.PackEntries, which writes only
	// regular files and directories. Anything else (symlink, hardlink, device)
	// is a crafted archive: refuse it loudly rather than silently dropping it,
	// because UnpackFiltered skips such entries without reporting them.
	if err := rejectSpecialEntries(buf.Bytes()); err != nil {
		slog.Warn("refused a credential push with a non-regular entry",
			"component", "runstore", "subsystem", "credential", "error", err)
		return status.Error(codes.InvalidArgument, err.Error())
	}
	// Only CredentialPushEntries may come back from a worker (issue #1542); every
	// other entry is dropped before it touches disk.
	skipped, err := sessionsnap.UnpackFiltered(bytes.NewReader(buf.Bytes()), staging, skipNonPushEntry)
	if err != nil {
		return err
	}
	logDroppedPushEntries(skipped)

	promoted, incoming, current, err := s.promoteCredential(staging)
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

// rejectSpecialEntries returns an error naming the first archive entry that is
// neither a regular file nor a directory.
func rejectSpecialEntries(archive []byte) error {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return fmt.Errorf("credential archive: gzip: %w", err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("credential archive: tar: %w", err)
		}
		if hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeDir {
			continue
		}
		return fmt.Errorf("credential archive: entry %q has type %q; only regular files and directories are accepted", hdr.Name, string(hdr.Typeflag))
	}
}

// logDroppedPushEntries reports the entries skipNonPushEntry dropped. Workers
// built before #1542 pack all of CredentialEntries, so dropping paths inside
// those entries is expected during a rollout and logged at Info. A path outside
// them (~/.gitconfig, ~/.bashrc, …) no worker ever packs: that is an attack
// signal and logged at Warn.
func logDroppedPushEntries(dropped []string) {
	if len(dropped) == 0 {
		return
	}
	var foreign []string
	for _, name := range dropped {
		if !insideCredentialEntries(name) && !insideLegacyCredentialRoots(name) {
			foreign = append(foreign, name)
		}
	}
	if len(foreign) > 0 {
		slog.Warn("dropped credential push entries outside the credential store; a worker tried to write elsewhere in the leader's $HOME",
			"component", "runstore", "subsystem", "credential", "foreign", foreign, "dropped", dropped)
		return
	}
	slog.Info("dropped leader-owned credential entries from a worker push (expected from workers built before #1542)",
		"component", "runstore", "subsystem", "credential", "dropped", dropped)
}

// insideCredentialEntries reports whether the archive name (as UnpackFiltered
// reports it, possibly with a trailing "/") is one of CredentialEntries or lies
// beneath one.
func insideCredentialEntries(name string) bool {
	name = strings.TrimSuffix(name, "/")
	for _, e := range CredentialEntries {
		e = filepath.ToSlash(e)
		if name == e || strings.HasPrefix(name, e+"/") {
			return true
		}
	}
	return false
}

// legacyCredentialRoots are the whole-directory entries the credential blob
// carried before it became a file allow-list (issue C1). Workers built before
// #1542 still push those trees, so a drop beneath them is expected rollout
// noise, not an attack signal.
var legacyCredentialRoots = []string{".claude", ".claude.json"}

func insideLegacyCredentialRoots(name string) bool {
	name = strings.TrimSuffix(name, "/")
	for _, e := range legacyCredentialRoots {
		if name == e || strings.HasPrefix(name, e+"/") {
			return true
		}
	}
	return false
}

// skipNonPushEntry is the UnpackFiltered predicate for a worker's credential
// push: it keeps exactly the CredentialPushEntries files and the directories
// leading to them, and skips everything else.
func skipNonPushEntry(name string) bool {
	for _, e := range CredentialPushEntries {
		e = filepath.ToSlash(e)
		if name == e || strings.HasPrefix(e, name+"/") {
			return false
		}
	}
	return true
}

// promoteCredential decides under credMu whether the staged push supersedes the
// leader's copy, and installs it when it does. It returns the decision and both
// expiries for the caller to log — the Ack is deliberately sent OUTSIDE the
// lock, because credMu also gates GetCredential (every worker's run start) and a
// stalled client must not be able to hold it through a network write.
func (s *Server) promoteCredential(staging string) (promoted bool, incoming, current int64, err error) {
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
	for _, e := range CredentialPushEntries {
		if err := installCredentialFile(filepath.Join(staging, e), filepath.Join(s.credentialHome, e), s.credentialHome); err != nil {
			return false, incoming, current, err
		}
	}
	return true, incoming, current, nil
}

// installCredentialFile replaces dst with the staged src by write-then-rename,
// so a concurrent GetCredential (or a crash mid-write) sees the old file or the
// new one, never a truncated one. A src the push did not carry is left alone:
// a push is an overlay and never deletes the leader's copy.
//
// The temp file is created in tmpDir, the leader's $HOME root: on the same
// filesystem as dst (so the rename is atomic) but outside CredentialEntries, so
// a crash before the rename cannot leave a stray file that GetCredential would
// then ship to every worker. (The staging dir cannot be renamed from: it sits
// beside $HOME, which in the shipped manifest is a PVC subPath mount, so it can
// be on a different filesystem.)
func installCredentialFile(src, dst, tmpDir string) error {
	data, err := os.ReadFile(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(tmpDir, ".agentloop-credential-push-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

// GetCredential streams the leader's Claude credential archive. It packs into a
// buffer under the lock (the credential is small) and streams without holding
// it, so a slow client cannot block a concurrent PutCredential. An
// unauthenticated leader packs to a valid empty archive.
func (s *Server) GetCredential(_ *runstorepb.GetCredentialRequest, stream grpc.ServerStreamingServer[runstorepb.CredentialChunk]) error {
	if s.noCredentialRPCs {
		return errCredentialRPCsOff
	}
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

// GetForgeToken returns a forge token for the calling worker Pod's own loop.
// The request names no repository on purpose: the loop comes from the Pod's
// authenticated identity, so a worker cannot obtain a token for another repo.
func (s *Server) GetForgeToken(ctx context.Context, _ *runstorepb.GetForgeTokenRequest) (*runstorepb.ForgeToken, error) {
	if s.forgeTokens == nil {
		return nil, status.Error(codes.FailedPrecondition, "runstore: the leader has no per-repo forge tokens configured")
	}
	c, ok := podCallerFrom(ctx)
	if !ok {
		return nil, status.Error(codes.PermissionDenied, "runstore: GetForgeToken needs an authenticated worker Pod")
	}
	token, expires, err := s.forgeTokens(ctx, c)
	if err != nil {
		slog.WarnContext(ctx, "forge token for worker failed", "component", "runstore", "loop", c.Loop, "pod", c.Pod, "err", err)
		if errors.Is(err, ErrForgeTokenRefused) {
			return nil, status.Errorf(codes.FailedPrecondition, "runstore: the leader refuses a forge token for loop %q; see the leader log", c.Loop)
		}
		return nil, status.Errorf(codes.Unavailable, "runstore: no forge token for loop %q right now; see the leader log", c.Loop)
	}
	return &runstorepb.ForgeToken{Token: token, ExpiresUnix: expires.Unix()}, nil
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

// errCredentialRPCsOff is what a worker gets for a credential RPC while every
// worker must use the model proxy.
var errCredentialRPCsOff = status.Error(codes.PermissionDenied,
	"runstore: the agent credential is not handed out: workers use the daemon's model proxy (#1585)")

// Serve registers a RunStore server backed by base (per-run files) and
// credentialHome (the global Claude credential) on lis and blocks until the
// listener errors or the server stops. Every RPC must carry a pod-bound worker
// token (WithPodAuthenticator), which limits it to the worker's own run. A
// server without an authenticator fails rather than run open; only tests can
// turn auth off (WithoutAuth in export_test.go). It is the leader daemon's
// entry point for the grpc backend.
func Serve(lis net.Listener, base, credentialHome string, opts ...ServerOption) error {
	rs := NewServer(base, credentialHome, opts...)
	if rs.podAuth == nil && !rs.noAuth {
		return errors.New("runstore: Serve needs WithPodAuthenticator (or WithoutAuth in tests)")
	}
	if rs.podAuth != nil && rs.noAuth {
		return errors.New("runstore: WithPodAuthenticator and WithoutAuth are exclusive")
	}
	auth := newAuthenticator(rs.podAuth)
	srv := grpc.NewServer(
		grpc.MaxRecvMsgSize(maxMsgBytes),
		grpc.MaxSendMsgSize(maxMsgBytes),
		grpc.UnaryInterceptor(auth.unary()),
		grpc.StreamInterceptor(auth.stream()),
	)
	runstorepb.RegisterRunStoreServer(srv, rs)
	return srv.Serve(lis)
}
