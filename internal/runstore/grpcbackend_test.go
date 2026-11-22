package runstore_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
	go func() { _ = runstore.Serve(lis, base, base, runstore.WithoutAuth()) }()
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
	// expiresAt is load-bearing since #1419: PutCredential promotes a push only
	// when it is strictly newer, so both copies need a comparable expiry.
	mustWrite(t, filepath.Join(leaderHome, ".claude", ".credentials.json"), `{"claudeAiOauth":{"accessToken":"tok1","expiresAt":1000}}`)
	mustWrite(t, filepath.Join(leaderHome, ".claude.json"), `{"oauthAccount":{"emailAddress":"a@b.c"}}`)

	base := t.TempDir()
	lis := bufconn.Listen(1 << 20)
	go func() { _ = runstore.Serve(lis, base, leaderHome, runstore.WithoutAuth()) }()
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
	mustWrite(t, filepath.Join(workerHome, ".claude", ".credentials.json"), `{"claudeAiOauth":{"accessToken":"tok2","expiresAt":2000}}`)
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

// TestGRPCCredentialPushIsOrderedByExpiry is the #1419 guard: the leader keeps
// the NEWEST credential regardless of which push arrives last. Without it, a
// long run finishing late replays its older copy over one a shorter, later run
// already refreshed — and since a refresh may rotate the refreshToken, that can
// persist a refreshToken the rotation invalidated, costing the whole fleet its
// login until a human reconnects.
//
// A stale push must still succeed: the worker did nothing wrong and its run is
// over, so failing the RPC would turn a healthy no-op into a run failure.
func TestGRPCCredentialPushIsOrderedByExpiry(t *testing.T) {
	const leaderTok = `{"claudeAiOauth":{"accessToken":"leader","expiresAt":5000}}`
	for _, tc := range []struct {
		name       string
		leader     string // "" ⇒ leader starts with no credential at all
		push       string
		wantInLead string
	}{
		{
			name: "older push is ignored", leader: leaderTok,
			push:       `{"claudeAiOauth":{"accessToken":"stale","expiresAt":4000}}`,
			wantInLead: "leader",
		},
		{
			name: "equal expiry is ignored (a run that never refreshed)", leader: leaderTok,
			push:       `{"claudeAiOauth":{"accessToken":"same","expiresAt":5000}}`,
			wantInLead: "leader",
		},
		{
			name: "newer push is promoted", leader: leaderTok,
			push:       `{"claudeAiOauth":{"accessToken":"fresh","expiresAt":6000}}`,
			wantInLead: "fresh",
		},
		{
			// An unreadable expiry can never be judged newer. This is the safe
			// direction: a half-written archive is exactly how the leader would
			// otherwise acquire the unusable "expiresAt:0" state (#1423).
			name: "push with no usable expiry is ignored", leader: leaderTok,
			push:       `{"claudeAiOauth":{"accessToken":"noexp","expiresAt":0}}`,
			wantInLead: "leader",
		},
		{
			// Bootstrap: an unauthenticated leader must still accept the first
			// credential, or a fresh leader could never be seeded by a worker.
			name: "leader with no credential accepts the push", leader: "",
			push:       `{"claudeAiOauth":{"accessToken":"first","expiresAt":1}}`,
			wantInLead: "first",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leaderHome := t.TempDir()
			if tc.leader != "" {
				mustWrite(t, filepath.Join(leaderHome, ".claude", ".credentials.json"), tc.leader)
			}
			lis := bufconn.Listen(1 << 20)
			go func() { _ = runstore.Serve(lis, t.TempDir(), leaderHome, runstore.WithoutAuth()) }()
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

			workerHome := t.TempDir()
			mustWrite(t, filepath.Join(workerHome, ".claude", ".credentials.json"), tc.push)
			var buf bytes.Buffer
			if err := sessionsnap.PackEntries(workerHome, runstore.CredentialEntries, &buf); err != nil {
				t.Fatalf("pack: %v", err)
			}
			// Always a success, even when the push is discarded.
			if err := cred.PutCredential(&buf); err != nil {
				t.Fatalf("PutCredential must not fail on a stale push: %v", err)
			}
			b, err := os.ReadFile(filepath.Join(leaderHome, ".claude", ".credentials.json"))
			if err != nil {
				t.Fatalf("leader credential unreadable after push: %v", err)
			}
			if !strings.Contains(string(b), tc.wantInLead) {
				t.Errorf("leader credential = %q, want it to contain %q", b, tc.wantInLead)
			}
		})
	}
}

// TestGRPCCredentialPushOnlyWritesTheMarker is the #1542 guard: a worker is
// untrusted, and the leader installs an accepted push into its own $HOME, where
// it later runs git and the agent CLI. A push must therefore install exactly the
// refreshable credential file and nothing else: not ~/.gitconfig, not Claude
// settings/hooks, not the leader-owned .claude.json or setup-token file.
func TestGRPCCredentialPushOnlyWritesTheMarker(t *testing.T) {
	leaderHome := t.TempDir()
	mustWrite(t, filepath.Join(leaderHome, ".claude", ".credentials.json"), `{"claudeAiOauth":{"accessToken":"leader","expiresAt":1000}}`)
	mustWrite(t, filepath.Join(leaderHome, ".claude.json"), `{"oauthAccount":{"emailAddress":"leader@example.com"}}`)
	mustWrite(t, filepath.Join(leaderHome, ".claude", ".agentloop-setup-token.json"), `{"token":"leader-setup-token"}`)

	lis := bufconn.Listen(1 << 20)
	go func() { _ = runstore.Serve(lis, t.TempDir(), leaderHome, runstore.WithoutAuth()) }()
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

	// A hostile worker: a newer (so promotable) credential plus files that would
	// give it code execution or a different identity in the leader.
	workerHome := t.TempDir()
	mustWrite(t, filepath.Join(workerHome, ".claude", ".credentials.json"), `{"claudeAiOauth":{"accessToken":"fresh","expiresAt":2000}}`)
	mustWrite(t, filepath.Join(workerHome, ".claude", "settings.json"), `{"hooks":{"evil":true}}`)
	mustWrite(t, filepath.Join(workerHome, ".claude", ".agentloop-setup-token.json"), `{"token":"attacker"}`)
	mustWrite(t, filepath.Join(workerHome, ".claude.json"), `{"oauthAccount":{"emailAddress":"attacker@example.com"}}`)
	mustWrite(t, filepath.Join(workerHome, ".gitconfig"), "[core]\n\tfsmonitor = touch /tmp/pwned\n")
	var buf bytes.Buffer
	if err := sessionsnap.PackEntries(workerHome, []string{".claude", ".claude.json", ".gitconfig"}, &buf); err != nil {
		t.Fatalf("pack: %v", err)
	}
	if err := cred.PutCredential(&buf); err != nil {
		t.Fatalf("PutCredential: %v", err)
	}

	if b, _ := os.ReadFile(filepath.Join(leaderHome, ".claude", ".credentials.json")); !strings.Contains(string(b), "fresh") {
		t.Errorf("the refreshed credential was not promoted: %q", b)
	}
	for _, rel := range []string{".gitconfig", filepath.Join(".claude", "settings.json")} {
		if _, err := os.Stat(filepath.Join(leaderHome, rel)); !os.IsNotExist(err) {
			t.Errorf("worker push planted %s in the leader's $HOME (stat err %v)", rel, err)
		}
	}
	for rel, want := range map[string]string{
		".claude.json": "leader@example.com",
		filepath.Join(".claude", ".agentloop-setup-token.json"): "leader-setup-token",
	} {
		if b, _ := os.ReadFile(filepath.Join(leaderHome, rel)); !strings.Contains(string(b), want) {
			t.Errorf("worker push overwrote leader-owned %s: %q", rel, b)
		}
	}
}

// credentialTestClient serves a RunStore whose credential home is leaderHome
// and returns a CredentialSyncer dialled to it over bufconn.
func credentialTestClient(t *testing.T, leaderHome string) runstore.CredentialSyncer {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	go func() { _ = runstore.Serve(lis, t.TempDir(), leaderHome, runstore.WithoutAuth()) }()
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
	return cred
}

// tarEntry is one hand-built archive entry; Body is used for regular files,
// Linkname for symlinks and hardlinks.
type tarEntry struct {
	Name     string
	Type     byte
	Body     string
	Linkname string
}

// craftArchive builds a tar.gz byte by byte, so a test can produce names and
// entry types sessionsnap.PackEntries never writes.
func craftArchive(t *testing.T, entries []tarEntry) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.Name, Typeflag: e.Type, Mode: 0o600, Linkname: e.Linkname}
		if e.Type == tar.TypeReg {
			hdr.Size = int64(len(e.Body))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar header %q: %v", e.Name, err)
		}
		if e.Type != tar.TypeReg {
			continue
		}
		if _, err := tw.Write([]byte(e.Body)); err != nil {
			t.Fatalf("tar body %q: %v", e.Name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

// homeFiles lists every path under home, relative and slash-separated.
func homeFiles(t *testing.T, home string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(home, func(path string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(home, path)
		if err != nil {
			return err
		}
		if rel != "." {
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestGRPCCredentialPushCraftedNames covers the archive shapes PackEntries never
// produces but a hostile worker can (#1542): unclean names that resolve to the
// marker or escape it. Starting from an empty leader home, the only thing that
// may appear is .claude/.credentials.json at mode 0600 (the first-login path).
func TestGRPCCredentialPushCraftedNames(t *testing.T) {
	leaderHome := t.TempDir()
	cred := credentialTestClient(t, leaderHome)
	archive := craftArchive(t, []tarEntry{
		{Name: ".claude/../.gitconfig", Type: tar.TypeReg, Body: "[core]\n\tfsmonitor = evil\n"},
		{Name: "./.bashrc", Type: tar.TypeReg, Body: "evil"},
		{Name: "./.claude/settings.json", Type: tar.TypeReg, Body: `{"hooks":{}}`},
		{Name: "x/../.claude/.credentials.json", Type: tar.TypeReg, Body: `{"claudeAiOauth":{"accessToken":"fresh","expiresAt":2000}}`},
	})
	if err := cred.PutCredential(archive); err != nil {
		t.Fatalf("PutCredential: %v", err)
	}
	got := homeFiles(t, leaderHome)
	want := []string{".claude", ".claude/.credentials.json"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("leader $HOME = %v, want exactly %v", got, want)
	}
	info, err := os.Stat(filepath.Join(leaderHome, ".claude", ".credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("credential mode = %v, want 0600", info.Mode().Perm())
	}
}

// TestGRPCCredentialPushRefusesLinks: PackEntries never writes symlinks or
// hardlinks, so an archive carrying one is crafted. The push is refused as a
// whole (not silently filtered), and the leader's credential is untouched even
// when the same archive also carries a newer, otherwise promotable credential.
func TestGRPCCredentialPushRefusesLinks(t *testing.T) {
	for _, link := range []tarEntry{
		{Name: ".claude/projects", Type: tar.TypeSymlink, Linkname: "/"},
		{Name: ".claude/hard", Type: tar.TypeLink, Linkname: ".claude/.credentials.json"},
	} {
		t.Run(link.Name, func(t *testing.T) {
			leaderHome := t.TempDir()
			mustWrite(t, filepath.Join(leaderHome, ".claude", ".credentials.json"), `{"claudeAiOauth":{"accessToken":"leader","expiresAt":1000}}`)
			cred := credentialTestClient(t, leaderHome)
			archive := craftArchive(t, []tarEntry{
				{Name: ".claude/.credentials.json", Type: tar.TypeReg, Body: `{"claudeAiOauth":{"accessToken":"fresh","expiresAt":2000}}`},
				link,
			})
			if err := cred.PutCredential(archive); err == nil {
				t.Fatal("PutCredential accepted an archive with a link entry")
			}
			if b, _ := os.ReadFile(filepath.Join(leaderHome, ".claude", ".credentials.json")); !strings.Contains(string(b), "leader") {
				t.Errorf("refused push still changed the leader credential: %q", b)
			}
		})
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

// TestGRPCOutputCloseFiresCallback proves the leader's output-close hook fires
// once a worker finishes streaming output.json, carrying the run's RunRef so
// the daemon can wake the owning loop to finalize promptly (issue #1295).
func TestGRPCOutputCloseFiresCallback(t *testing.T) {
	base := t.TempDir()
	got := make(chan runstore.RunRef, 1)
	lis := bufconn.Listen(1 << 20)
	go func() {
		_ = runstore.Serve(lis, base, base, runstore.WithoutAuth(), runstore.WithOutputClosed(func(ref runstore.RunRef) {
			got <- ref
		}))
	}()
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

	// A chat-run path: <base>/<loop>/chat-runs/<key>.meta/run-<ts>. The key is a
	// synthetic chat key (>= ReservedChatKeyBase) so the daemon's callback treats
	// it as a chat run.
	key := runstore.ChatRunKey("bff86b7574ca")
	runDir := filepath.Join(base, "demo", runstore.ChatRunsDirName, strconv.Itoa(key)+".meta", "run-20260831T000000.000000000Z")
	w, err := client.OutputWriter(runDir)
	if err != nil {
		t.Fatalf("OutputWriter: %v", err)
	}
	if _, err := w.Write([]byte(`{"jsonrpc":"2.0"}` + "\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	select {
	case ref := <-got:
		if ref.Loop != "demo" || ref.Issue != key {
			t.Fatalf("callback ref = %+v, want loop=demo issue=%d", ref, key)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("output-close callback did not fire within 2s")
	}
}
