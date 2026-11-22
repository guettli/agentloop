package runstore

import (
	"context"
	"strings"
	"testing"

	"google.golang.org/grpc/test/bufconn"
)

// TestServeRefusesToRunOpen: with the shared RUNSTORE_TOKEN gone (#1540), a
// server without a Pod authenticator would accept every caller. Serve must
// refuse that unless the caller asked for it (WithoutAuth, tests only), and
// must not accept both options at once.
func TestServeRefusesToRunOpen(t *testing.T) {
	podAuth := WithPodAuthenticator(func(context.Context, string) (PodCaller, error) { return PodCaller{}, nil })
	cases := map[string]struct {
		opts []ServerOption
		want string
	}{
		"no authenticator": {want: "needs WithPodAuthenticator"},
		"both options":     {opts: []ServerOption{podAuth, WithoutAuth()}, want: "exclusive"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			lis := bufconn.Listen(1 << 20)
			t.Cleanup(func() { _ = lis.Close() })
			err := Serve(lis, t.TempDir(), t.TempDir(), tc.opts...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Serve: err = %v, want one mentioning %q", err, tc.want)
			}
		})
	}
}
