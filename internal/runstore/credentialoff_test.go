package runstore

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/guettli/agentloop/internal/runstore/runstorepb"
)

// TestCredentialRPCsOff: with every worker on the model proxy (#1585), no
// worker may read or write the leader's subscription credential.
func TestCredentialRPCsOff(t *testing.T) {
	podAuth := func(context.Context, string) (PodCaller, error) {
		return PodCaller{Pod: "worker-7", Loop: "demo", Issue: 7}, nil
	}
	_, dial := serveTest(t, WithPodAuthenticator(podAuth), WithCredentialRPCs(false))
	c := dial(testPodToken)
	ctx := context.Background()

	get, err := c.GetCredential(ctx, &runstorepb.GetCredentialRequest{})
	if err == nil {
		_, err = get.Recv()
	}
	wantCode(t, "GetCredential", err, codes.PermissionDenied)

	put, err := c.PutCredential(ctx)
	if err == nil {
		_ = put.Send(&runstorepb.CredentialChunk{Data: []byte("x")})
		_, err = put.CloseAndRecv()
	}
	wantCode(t, "PutCredential", err, codes.PermissionDenied)

	// The run RPCs still work.
	_, err = c.GetPrompt(ctx, ref("demo", 7))
	if c := status.Code(err); c == codes.PermissionDenied || c == codes.Unauthenticated {
		t.Fatalf("GetPrompt refused: %v", err)
	}
}
