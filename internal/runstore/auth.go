package runstore

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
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

// checkToken authenticates an incoming RPC against want. An empty want disables
// auth (used in tests and until the token Secret is wired in Phase 3).
func checkToken(ctx context.Context, want string) error {
	if want == "" {
		return nil
	}
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return status.Error(codes.Unauthenticated, "runstore: missing metadata")
	}
	for _, v := range md.Get("authorization") {
		if v == "Bearer "+want {
			return nil
		}
	}
	return status.Error(codes.Unauthenticated, "runstore: invalid or missing bearer token")
}
