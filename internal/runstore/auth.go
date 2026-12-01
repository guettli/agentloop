package runstore

import (
	"context"
	"crypto/sha256"
	"errors"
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

// tokenFile is a grpc PerRPCCredentials that reads the bearer token from a
// file on every call: a worker's Pod-bound RunStore token (#1540). Transport
// security is not required because the worker↔leader hop is in-cluster (or
// over the wg mesh to the p16/tc virtual nodes); mTLS is a later follow-up
// (#1089).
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

// PodCaller is the run a pod-bound token belongs to, read from Pod metadata
// the worker cannot change.
type PodCaller struct {
	// Pod is the worker Pod's name, for logs.
	Pod string
	// Loop and Issue are the run the Pod was dispatched for. Issue is the
	// synthetic key for a repo-chat run (see ChatRunKey).
	Loop  string
	Issue int
	// RunTS is the Pod's own run (RunRef.RunTS) and Session its acpx session,
	// whose snapshot it may read and write (SessionSnapshotRunTS). Both empty
	// means a Pod dispatched before the leader recorded them; it is limited to
	// its loop and issue only. Remove that case once no such Pod can be
	// running.
	RunTS   string
	Session string
	// RepoURL is the forge repo the Pod was dispatched for (a Pod
	// annotation); empty for a Pod from an older leader.
	RepoURL string
	// Expires is when the token stops being valid. The verdict is never
	// cached past it.
	Expires time.Time
}

// PodAuthenticator verifies a pod-bound worker token (issue #1540 step 1) and
// returns the run it belongs to. The daemon wires a Kubernetes TokenReview
// implementation (internal/k8s); runstore stays free of Kubernetes code.
//
// An error that wraps ErrTokenRejected (see Rejected) is a verdict: the token
// is not valid. Any other error means no verdict was reached (apiserver
// unreachable, timeout), and callers answer "retry" instead of "refused".
type PodAuthenticator func(ctx context.Context, token string) (PodCaller, error)

// ErrTokenRejected marks a definite verdict on a worker token: it is not
// valid for any run. An authenticator error that does not wrap it means the
// authenticator could not decide, and the caller must retry (#1591).
var ErrTokenRejected = errors.New("runstore: worker token rejected")

// Rejected returns an error that wraps ErrTokenRejected. format may use %w.
// format is passed to fmt.Errorf as is, so go vet checks the callers.
func Rejected(format string, a ...any) error {
	return fmt.Errorf("%w: %w", fmt.Errorf(format, a...), ErrTokenRejected)
}

// IsRejected reports whether err is a definite rejection of a worker token,
// as opposed to an authenticator that could not reach a verdict.
func IsRejected(err error) bool {
	return errors.Is(err, ErrTokenRejected)
}

// WithPodAuthenticator makes Serve accept pod-bound worker tokens, the only
// credential it takes. A caller authenticated this way may only use the RPCs
// in podMethods, and only for its own loop and issue.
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
// anything it likes into its own output and stderr. With the shared
// RUNSTORE_TOKEN gone (#1540), no gRPC caller may stage a prompt; only a test
// server started WithoutAuth serves PutPrompt.
//
// The credential RPCs are refused (WithCredentialRPCs(false)) when every
// worker uses the model proxy (#1585); PutCredential is filtered to the token
// file (#1542).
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
	runstorepb.RunStore_GetForgeToken_FullMethodName:      true,
}

// caller is who an RPC comes from. pod is nil only on a server started
// WithoutAuth, where every caller may call everything.
type caller struct {
	pod *PodCaller
}

// podVerdictTTL bounds how long a successful TokenReview is reused. A worker
// makes a handful of RPCs per run; caching keeps that from becoming one
// TokenReview each. A pod-bound token is invalidated when its Pod is deleted,
// so this is also how long a token can outlive its Pod here.
const podVerdictTTL = time.Minute

type authenticator struct {
	// pod verifies worker tokens. nil means auth is off (WithoutAuth).
	pod PodAuthenticator
	now func() time.Time

	mu       sync.Mutex
	verdicts map[[sha256.Size]byte]PodCaller
}

func newAuthenticator(pod PodAuthenticator) *authenticator {
	return &authenticator{pod: pod, now: time.Now, verdicts: map[[sha256.Size]byte]PodCaller{}}
}

// enabled reports whether callers must authenticate.
func (a *authenticator) enabled() bool {
	return a.pod != nil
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
		pc, err := a.podCaller(ctx, token)
		if IsRejected(err) {
			slog.WarnContext(ctx, "runstore: rejected worker token", "component", "runstore", "err", err)
			return caller{}, status.Error(codes.Unauthenticated, "runstore: invalid worker token")
		}
		if err != nil {
			// No verdict (apiserver down, timeout). Unavailable is the code
			// the worker's client retries (client.go); Unauthenticated would
			// fail the run for a blip.
			slog.WarnContext(ctx, "runstore: could not verify worker token", "component", "runstore", "err", err)
			return caller{}, status.Error(codes.Unavailable, "runstore: cannot verify the worker token right now; retry")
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

// snapshotMethods are the podMethods keyed by the session snapshot
// (SessionSnapshotRunTS) instead of the run.
var snapshotMethods = map[string]bool{
	runstorepb.RunStore_PutSessionSnapshot_FullMethodName: true,
	runstorepb.RunStore_GetSessionSnapshot_FullMethodName: true,
}

// refHolder is a request that names a run: PutBytesRequest, WriteChunk and
// SnapshotChunk.
type refHolder interface {
	GetRef() *runstorepb.RunRef
}

// authorize checks that c may send msg on method: a pod only the podMethods,
// and only for its own run, or its own session's snapshot. Without auth (pod
// nil) everything is allowed.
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
	case *runstorepb.GetForgeTokenRequest:
		return nil // names no repo: the handler uses the caller's own loop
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
	if c.pod.RunTS == "" && c.pod.Session == "" {
		return nil // a Pod from before run binding, see PodCaller
	}
	want := c.pod.RunTS
	if snapshotMethods[method] {
		want = SessionSnapshotRunTS(c.pod.Session)
	}
	if ref.GetRunTs() != want {
		return status.Error(codes.PermissionDenied, fmt.Sprintf(
			"runstore: Pod %s may only access run %q on %s, not %q",
			c.pod.Pod, want, method, ref.GetRunTs()))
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
		if c.pod != nil {
			ctx = context.WithValue(ctx, podCallerKey{}, *c.pod)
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

// CachePodAuthenticator wraps fn with the same verdict cache the RunStore
// server uses (podVerdictTTL; shorter only if fn sets PodCaller.Expires,
// which the daemon's TokenReview does not), for other
// callers of Pod-bound tokens such as the model proxy (#1585). A worker sends
// many model requests per run; without the cache each would cost a
// TokenReview and a Pod lookup.
func CachePodAuthenticator(fn PodAuthenticator) PodAuthenticator {
	return newAuthenticator(fn).podCaller
}

// podCallerKey carries the authenticated PodCaller into unary handlers.
type podCallerKey struct{}

// podCallerFrom returns the worker Pod that sent a unary RPC. ok is false on a
// server started WithoutAuth, where there is no caller identity.
func podCallerFrom(ctx context.Context) (PodCaller, bool) {
	c, ok := ctx.Value(podCallerKey{}).(PodCaller)
	return c, ok
}
