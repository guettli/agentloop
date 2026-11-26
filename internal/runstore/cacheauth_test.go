package runstore_test

import (
	"context"
	"testing"

	"github.com/guettli/agentloop/internal/runstore"
)

func TestCachePodAuthenticatorReusesVerdict(t *testing.T) {
	calls := 0
	auth := runstore.CachePodAuthenticator(func(context.Context, string) (runstore.PodCaller, error) {
		calls++
		return runstore.PodCaller{Pod: "p", Loop: "l", Issue: 1}, nil
	})
	for range 3 {
		pc, err := auth(context.Background(), "tok")
		if err != nil || pc.Pod != "p" {
			t.Fatalf("got %+v, %v", pc, err)
		}
	}
	if calls != 1 {
		t.Fatalf("authenticator called %d times, want 1", calls)
	}
}
