package runstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/guettli/agentloop/internal/runstore/runstorepb"
)

func forgeTokenServer(t *testing.T, fn ForgeTokenFunc) func(token string) runstorepb.RunStoreClient {
	t.Helper()
	podAuth := func(_ context.Context, token string) (PodCaller, error) {
		if token != testPodToken {
			return PodCaller{}, Rejected("unknown token")
		}
		return PodCaller{Pod: "worker-7", Loop: "demo", Issue: 7}, nil
	}
	opts := []ServerOption{WithPodAuthenticator(podAuth)}
	if fn != nil {
		opts = append(opts, WithForgeTokens(fn))
	}
	_, dial := serveTest(t, opts...)
	return dial
}

// The leader mints for the caller's own loop; the request cannot name another.
func TestGetForgeTokenUsesCallersLoop(t *testing.T) {
	exp := time.Unix(1_900_000_000, 0)
	var asked string
	dial := forgeTokenServer(t, func(_ context.Context, loop string) (string, time.Time, error) {
		asked = loop
		return "ghs_x", exp, nil
	})
	got, err := dial(testPodToken).GetForgeToken(context.Background(), &runstorepb.GetForgeTokenRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if asked != "demo" || got.GetToken() != "ghs_x" || got.GetExpiresUnix() != exp.Unix() {
		t.Fatalf("asked %q, got %v", asked, got)
	}
}

func TestGetForgeTokenNotConfigured(t *testing.T) {
	dial := forgeTokenServer(t, nil)
	_, err := dial(testPodToken).GetForgeToken(context.Background(), &runstorepb.GetForgeTokenRequest{})
	wantCode(t, "not configured", err, codes.FailedPrecondition)
}

func TestGetForgeTokenMintError(t *testing.T) {
	dial := forgeTokenServer(t, func(context.Context, string) (string, time.Time, error) {
		return "", time.Time{}, errors.New("not installed")
	})
	_, err := dial(testPodToken).GetForgeToken(context.Background(), &runstorepb.GetForgeTokenRequest{})
	wantCode(t, "mint error", err, codes.Unavailable)
}

func TestGetForgeTokenNeedsPod(t *testing.T) {
	dial := forgeTokenServer(t, func(context.Context, string) (string, time.Time, error) {
		t.Error("minted for an unknown caller")
		return "", time.Time{}, nil
	})
	_, err := dial("bogus").GetForgeToken(context.Background(), &runstorepb.GetForgeTokenRequest{})
	wantCode(t, "unknown token", err, codes.Unauthenticated)

	// A server without auth has no caller identity, so it must not mint.
	_, noAuthDial := serveTest(t, WithoutAuth(), WithForgeTokens(func(context.Context, string) (string, time.Time, error) {
		t.Error("minted without a caller")
		return "", time.Time{}, nil
	}))
	_, err = noAuthDial("").GetForgeToken(context.Background(), &runstorepb.GetForgeTokenRequest{})
	wantCode(t, "no auth", err, codes.PermissionDenied)
}
