package runstore

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/guettli/agentloop/internal/runstore/runstorepb"
)

// bearerToken is a grpc PerRPCCredentials that attaches "authorization: Bearer
// <token>" to every call. Transport security is not required because the
// worker↔leader hop is in-cluster (or over the wg mesh once workers move to the
// p16/tc virtual nodes); mTLS is a later follow-up (#1089).
type bearerToken string

func (t bearerToken) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	if t == "" {
		return nil, nil
	}
	return map[string]string{"authorization": "Bearer " + string(t)}, nil
}

func (bearerToken) RequireTransportSecurity() bool { return false }

// tokenFile is a grpc PerRPCCredentials that reads the bearer token from a
// file on every call: a worker's Pod-bound RunStore token (#1540).
type tokenFile string

func (f tokenFile) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	token, err := readTokenFile(string(f))
	if err != nil {
		return nil, err
	}
	return map[string]string{"authorization": "Bearer " + token}, nil
}

func (tokenFile) RequireTransportSecurity() bool { return false }

// readTokenFile returns the trimmed token in path. An empty file is an error:
// sending no credential would only fail later with a less clear message.
func readTokenFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("runstore: read token file: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("runstore: token file %s is empty", path)
	}
	return token, nil
}

// PodCaller is the run a pod-bound token belongs to: the worker Pod's own loop
// and issue, read from labels the worker cannot change.
type PodCaller struct {
	// Pod is the worker Pod's name, for logs.
	Pod string
	// Loop and Issue are the run the Pod was dispatched for. Issue is the
	// synthetic key for a repo-chat run (see ChatRunKey).
	Loop  string
	Issue int
	// Expires is when the token stops being valid. The verdict is never
	// cached past it.
	Expires time.Time
}

// PodAuthenticator verifies a pod-bound worker token (issue #1540 step 1) and
// returns the run it belongs to. The daemon wires a Kubernetes TokenReview
// implementation (internal/k8s); runstore stays free of Kubernetes code.
type PodAuthenticator func(ctx context.Context, token string) (PodCaller, error)

// WithPodAuthenticator makes Serve accept pod-bound worker tokens next to the
// shared token. A caller authenticated this way may only use the RPCs in
// podMethods, and only for its own loop and issue.
func WithPodAuthenticator(fn PodAuthenticator) ServerOption {
	return func(s *Server) { s.podAuth = fn }
}

// podMethods are the RPCs a worker Pod may call, for its own run only.
// PutPrompt is missing on purpose: the leader stages the prompt through the fs
// backend, and no worker writes one. agent.Run on the worker needs the other
// two run RPCs #1561 had left out: it reads its own output.json back after the
// agent exits to parse the result (GetOutput), and it records the agent that
// finally ran, after a fallback, in its own acpx-config (PutConfig). The
// leader reads that config only to show it; the worker can already put
// anything it likes into its own output and stderr.
//
// The credential RPCs stay until #1540 step 3 moves the Anthropic credential
// out of the worker; PutCredential is already filtered to the token file
// (#1542).
var podMethods = map[string]bool{
	runstorepb.RunStore_GetPrompt_FullMethodName:          true,
	runstorepb.RunStore_GetConfig_FullMethodName:          true,
	runstorepb.RunStore_PutConfig_FullMethodName:          true,
	runstorepb.RunStore_PutOutput_FullMethodName:          true,
	runstorepb.RunStore_GetOutput_FullMethodName:          true,
	runstorepb.RunStore_PutStderr_FullMethodName:          true,
	runstorepb.RunStore_PutSessionSnapshot_FullMethodName: true,
	runstorepb.RunStore_GetSessionSnapshot_FullMethodName: true,
	runstorepb.RunStore_GetCredential_FullMethodName:      true,
	runstorepb.RunStore_PutCredential_FullMethodName:      true,
}

// caller is who an RPC comes from. pod is nil for the shared token, which may
// call everything (the leader, and workers until the shared token is retired).
type caller struct {
	pod *PodCaller
}

// podVerdictTTL bounds how long a successful TokenReview is reused. A worker
// makes a handful of RPCs per run; caching keeps that from becoming one
// TokenReview each. A pod-bound token is invalidated when its Pod is deleted,
// so this is also how long a token can outlive its Pod here.
const podVerdictTTL = time.Minute

// sharedTokenLogEvery rate-limits the "shared token used" log line, which
// tells the operator whether anything still relies on RUNSTORE_TOKEN.
const sharedTokenLogEvery = 10 * time.Minute

type authenticator struct {
	shared string
	pod    PodAuthenticator
	now    func() time.Time

	mu             sync.Mutex
	verdicts       map[[sha256.Size]byte]PodCaller
	lastSharedNote time.Time
}

func newAuthenticator(shared string, pod PodAuthenticator) *authenticator {
	return &authenticator{shared: shared, pod: pod, now: time.Now, verdicts: map[[sha256.Size]byte]PodCaller{}}
}

// enabled reports whether any credential is required. With neither a shared
// token nor a pod authenticator, auth is off (tests).
func (a *authenticator) enabled() bool {
	return a.shared != "" || a.pod != nil
}

// authenticate resolves the bearer token of an incoming RPC to a caller.
func (a *authenticator) authenticate(ctx context.Context) (caller, error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return caller{}, status.Error(codes.Unauthenticated, "runstore: missing metadata")
	}
	for _, v := range md.Get("authorization") {
		token, ok := strings.CutPrefix(v, "Bearer ")
		if !ok || token == "" {
			continue
		}
		if a.shared != "" && subtle.ConstantTimeCompare([]byte(token), []byte(a.shared)) == 1 {
			a.noteShared(ctx)
			return caller{}, nil
		}
		if a.pod == nil {
			continue
		}
		pc, err := a.podCaller(ctx, token)
		if err != nil {
			slog.WarnContext(ctx, "runstore: rejected worker token", "component", "runstore", "err", err)
			return caller{}, status.Error(codes.Unauthenticated, "runstore: invalid worker token")
		}
		return caller{pod: &pc}, nil
	}
	return caller{}, status.Error(codes.Unauthenticated, "runstore: invalid or missing bearer token")
}

func (a *authenticator) podCaller(ctx context.Context, token string) (PodCaller, error) {
	key := sha256.Sum256([]byte(token))
	now := a.now()
	a.mu.Lock()
	pc, hit := a.verdicts[key]
	a.mu.Unlock()
	if hit && now.Before(pc.Expires) {
		return pc, nil
	}
	pc, err := a.pod(ctx, token)
	if err != nil {
		return PodCaller{}, err
	}
	until := now.Add(podVerdictTTL)
	if !pc.Expires.IsZero() && pc.Expires.Before(until) {
		until = pc.Expires
	}
	cached := pc
	cached.Expires = until
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, v := range a.verdicts {
		if !now.Before(v.Expires) {
			delete(a.verdicts, k)
		}
	}
	a.verdicts[key] = cached
	return pc, nil
}

// noteShared logs, at most every sharedTokenLogEvery, that the shared token
// was used. Once workers present pod-bound tokens, its absence from the log
// shows the shared token can be retired.
func (a *authenticator) noteShared(ctx context.Context) {
	if a.pod == nil {
		return
	}
	now := a.now()
	a.mu.Lock()
	due := now.Sub(a.lastSharedNote) >= sharedTokenLogEvery
	if due {
		a.lastSharedNote = now
	}
	a.mu.Unlock()
	if due {
		slog.InfoContext(ctx, "runstore: RPC authenticated with the shared RUNSTORE_TOKEN (logged at most every 10m)",
			"component", "runstore")
	}
}

// refHolder is a request that names a run: PutBytesRequest, WriteChunk and
// SnapshotChunk.
type refHolder interface {
	GetRef() *runstorepb.RunRef
}

// authorize checks that c may send msg on method. The shared token may do
// anything; a pod only the podMethods, and only for its own run.
func authorize(c caller, method string, msg any) error {
	if c.pod == nil {
		return nil
	}
	if !podMethods[method] {
		return status.Errorf(codes.PermissionDenied, "runstore: %s is not allowed for worker Pods", method)
	}
	var ref *runstorepb.RunRef
	switch m := msg.(type) {
	case *runstorepb.RunRef:
		ref = m
	case refHolder:
		ref = m.GetRef()
	case *runstorepb.CredentialChunk, *runstorepb.GetCredentialRequest:
		return nil // the credential is not keyed by a run
	default:
		return status.Errorf(codes.PermissionDenied, "runstore: %s: unexpected message %T", method, msg)
	}
	if ref == nil {
		return status.Errorf(codes.PermissionDenied, "runstore: %s: message names no run", method)
	}
	// Loop and Issue alone are not enough: the path also contains RunTs, so
	// it must be a plain segment too (RunRef.Validate). runDir checks this
	// again for every caller.
	if err := (RunRef{Loop: ref.GetLoop(), Issue: int(ref.GetIssue()), RunTS: ref.GetRunTs()}).Validate(); err != nil {
		return status.Errorf(codes.PermissionDenied, "runstore: %s: %v", method, err)
	}
	if ref.GetLoop() != c.pod.Loop || ref.GetIssue() != int64(c.pod.Issue) {
		return status.Error(codes.PermissionDenied, fmt.Sprintf(
			"runstore: Pod %s may only access loop %q issue %d, not loop %q issue %d",
			c.pod.Pod, c.pod.Loop, c.pod.Issue, ref.GetLoop(), ref.GetIssue()))
	}
	return nil
}

func (a *authenticator) unary() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if !a.enabled() {
			return handler(ctx, req)
		}
		c, err := a.authenticate(ctx)
		if err != nil {
			return nil, err
		}
		if err := authorize(c, info.FullMethod, req); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}

func (a *authenticator) stream() grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if !a.enabled() {
			return handler(srv, ss)
		}
		c, err := a.authenticate(ss.Context())
		if err != nil {
			return err
		}
		if c.pod != nil && !podMethods[info.FullMethod] {
			return status.Errorf(codes.PermissionDenied, "runstore: %s is not allowed for worker Pods", info.FullMethod)
		}
		return handler(srv, &authorizedStream{ServerStream: ss, caller: c, method: info.FullMethod})
	}
}

// authorizedStream checks every message the client sends, so a stream cannot
// open with the caller's own run and switch to another in a later chunk.
type authorizedStream struct {
	grpc.ServerStream
	caller caller
	method string
}

func (s *authorizedStream) RecvMsg(m any) error {
	if err := s.ServerStream.RecvMsg(m); err != nil {
		return err
	}
	return authorize(s.caller, s.method, m)
}
