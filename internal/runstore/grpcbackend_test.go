package runstore_test

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/guettli/agentloop/internal/runstore"
	"github.com/guettli/agentloop/internal/sessionsnap"
)

// TestGRPCConformance drives the same conformance suite the fs backend passes
// against the grpc backend over an in-process (bufconn) client↔server, so every
// round-trip really crosses the wire and lands on the server's PVC dir.
func TestGRPCConformance(t *testing.T) {
	base := t.TempDir()
	lis := bufconn.Listen(1 << 20)
	go func() { _ = runstore.Serve(lis, base, base, "") }()
	t.Cleanup(func() { _ = lis.Close() })

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := runstore.NewGRPCClient(conn)

	var n int64
	runConformance(t, func(t *testing.T) (runstore.RunStore, string) {
		id := atomic.AddInt64(&n, 1)
		// A valid <base>/<loop>/issues/<N>.meta/run-<ts> path: the client parses the
		// tail into a RunRef, the server maps it back under base to the same dir.
		return client, filepath.Join(base, "demo", "issues", "1.meta", "run-"+strconv.FormatInt(id, 10))
	})
}

// TestGRPCCredentialRoundTrip exercises the fleet-global Claude credential sync:
// a worker pulls the leader's credential, refreshes the token locally, and pushes
// it back so the leader's durable copy reflects the refresh. Both .claude/ (the
// token) and the sibling .claude.json (account identity) must round-trip.
func TestGRPCCredentialRoundTrip(t *testing.T) {
	leaderHome := t.TempDir()
	mustWrite(t, filepath.Join(leaderHome, ".claude", ".credentials.json"), `{"claudeAiOauth":{"accessToken":"tok1"}}`)
	mustWrite(t, filepath.Join(leaderHome, ".claude.json"), `{"oauthAccount":{"emailAddress":"a@b.c"}}`)

	base := t.TempDir()
	lis := bufconn.Listen(1 << 20)
	go func() { _ = runstore.Serve(lis, base, leaderHome, "") }()
	t.Cleanup(func() { _ = lis.Close() })
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	cred, ok := runstore.NewGRPCClient(conn).(runstore.CredentialSyncer)
	if !ok {
		t.Fatal("grpc client does not implement CredentialSyncer")
	}

	// Worker pulls the credential into its fresh emptyDir HOME.
	workerHome := t.TempDir()
	rc, err := cred.GetCredential()
	if err != nil {
		t.Fatalf("GetCredential: %v", err)
	}
	if err := sessionsnap.Unpack(rc, workerHome); err != nil {
		t.Fatalf("unpack credential: %v", err)
	}
	_ = rc.Close()
	if b, err := os.ReadFile(filepath.Join(workerHome, ".claude", ".credentials.json")); err != nil || !strings.Contains(string(b), "tok1") {
		t.Fatalf(".credentials.json = %q, err %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(workerHome, ".claude.json")); err != nil {
		t.Fatalf(".claude.json did not round-trip: %v", err)
	}

	// The in-run CLI refreshes the token; the worker pushes the refreshed copy back.
	mustWrite(t, filepath.Join(workerHome, ".claude", ".credentials.json"), `{"claudeAiOauth":{"accessToken":"tok2"}}`)
	var buf bytes.Buffer
	if err := sessionsnap.PackEntries(workerHome, runstore.CredentialEntries, &buf); err != nil {
		t.Fatalf("pack: %v", err)
	}
	if err := cred.PutCredential(&buf); err != nil {
		t.Fatalf("PutCredential: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(leaderHome, ".claude", ".credentials.json")); !strings.Contains(string(b), "tok2") {
		t.Fatalf("leader credential not refreshed: %q", b)
	}
}

func mustWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}
