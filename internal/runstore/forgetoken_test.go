package runstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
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
		return PodCaller{Pod: "worker-7", Loop: "demo", Issue: 7, RepoURL: "https://github.com/o/demo"}, nil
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
	var asked PodCaller
	dial := forgeTokenServer(t, func(_ context.Context, c PodCaller) (string, time.Time, error) {
		asked = c
		return "ghs_x", exp, nil
	})
	got, err := dial(testPodToken).GetForgeToken(context.Background(), &runstorepb.GetForgeTokenRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if asked.Loop != "demo" || asked.RepoURL != "https://github.com/o/demo" || got.GetToken() != "ghs_x" || got.GetExpiresUnix() != exp.Unix() {
		t.Fatalf("asked %+v, got %v", asked, got)
	}
}

func TestGetForgeTokenNotConfigured(t *testing.T) {
	dial := forgeTokenServer(t, nil)
	_, err := dial(testPodToken).GetForgeToken(context.Background(), &runstorepb.GetForgeTokenRequest{})
	wantCode(t, "not configured", err, codes.FailedPrecondition)
}

// A retryable failure is UNAVAILABLE, a refusal FAILED_PRECONDITION; the
// worker gets neither error's text (it stays in the leader log).
func TestGetForgeTokenErrors(t *testing.T) {
	for _, c := range []struct {
		err  error
		code codes.Code
	}{
		{errors.New("github 502 secret-detail"), codes.Unavailable},
		{fmt.Errorf("%w: not installed secret-detail", ErrForgeTokenRefused), codes.FailedPrecondition},
	} {
		dial := forgeTokenServer(t, func(context.Context, PodCaller) (string, time.Time, error) {
			return "", time.Time{}, c.err
		})
		_, err := dial(testPodToken).GetForgeToken(context.Background(), &runstorepb.GetForgeTokenRequest{})
		wantCode(t, c.err.Error(), err, c.code)
		if strings.Contains(err.Error(), "secret-detail") {
			t.Errorf("worker sees the leader's error text: %v", err)
		}
	}
}

func TestGetForgeTokenNeedsPod(t *testing.T) {
	dial := forgeTokenServer(t, func(context.Context, PodCaller) (string, time.Time, error) {
		t.Error("minted for an unknown caller")
		return "", time.Time{}, nil
	})
	_, err := dial("bogus").GetForgeToken(context.Background(), &runstorepb.GetForgeTokenRequest{})
	wantCode(t, "unknown token", err, codes.Unauthenticated)

	// A server without auth has no caller identity, so it must not mint.
	_, noAuthDial := serveTest(t, WithoutAuth(), WithForgeTokens(func(context.Context, PodCaller) (string, time.Time, error) {
		t.Error("minted without a caller")
		return "", time.Time{}, nil
	}))
	_, err = noAuthDial("").GetForgeToken(context.Background(), &runstorepb.GetForgeTokenRequest{})
	wantCode(t, "no auth", err, codes.PermissionDenied)
}
