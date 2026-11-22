package agent

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/guettli/agentloop/internal/runstore"
)

// TestRunSurfacesResultErrorToStderrGRPC is the issue #1117 acceptance test.
// With the grpc RunStore backend (a PV-free worker, #1089) the worker Pod has
// no shared run directory, so spec.StderrPath does not exist on the worker. The
// failure-path result-error line must therefore ride the same RunStore stderr
// writer the acpx stream did and land in the leader's stderr file — instead of
// dropping into a "no such file or directory" WARN against a reopened local
// path (the old appendResultErrorLine behaviour this issue fixes).
func TestRunSurfacesResultErrorToStderrGRPC(t *testing.T) {
	// Leader-side PVC root the RunStore server persists onto.
	base := t.TempDir()
	lis := bufconn.Listen(1 << 20)
	// The worker of loop "demo" issue 1 with its Pod-bound token, as a
	// TokenReview would vouch for it: the worker reads its own output back
	// (GetOutput), which a Pod-bound token must allow.
	podAuth := runstore.WithPodAuthenticator(func(_ context.Context, token string) (runstore.PodCaller, error) {
		if token != "worker-token" {
			return runstore.PodCaller{}, errors.New("unknown token")
		}
		return runstore.PodCaller{Pod: "w", Loop: "demo", Issue: 1}, nil
	})
	go func() { _ = runstore.Serve(lis, base, base, "", podAuth) }()
	t.Cleanup(func() { _ = lis.Close() })

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(workerBearer{}),
	)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// Route the agent package's store through the grpc client for this test, so
	// every output.json / stderr write crosses the wire to the leader instead of
	// touching a local run dir.
	prev := fsStore
	SetStore(runstore.NewGRPCClient(conn))
	t.Cleanup(func() { SetStore(prev) })

	// Capture slog so we can assert the old failure-path WARN is gone.
	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	dir := t.TempDir()
	cloneDir := filepath.Join(dir, "clone")
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A logical run dir carrying the <loop>/issues/<N>.meta/run-<ts> tail the
	// grpc client parses into a RunRef. It has NO local existence — the whole
	// point of a PV-free worker — so any diagnostic that reopens it locally
	// would fail; the server maps the RunRef under base.
	workerRunDir := filepath.Join(dir, "demo", "issues", "1.meta", "run-1")

	stub := filepath.Join(dir, "fakeacpx")
	script := `#!/bin/sh
for a in "$@"; do
  if [ "$a" = "ensure" ]; then exit 0; fi
done
printf '[acpx] session agentloop-r-issue-1 (u) · /cwd · agent needs reconnect\n' >&2
printf '{"jsonrpc":"2.0","error":{"code":-32000,"message":"Internal error: You'"'"'ve hit your session limit · resets 9:50pm (UTC)","data":{"errorKind":"rate_limit"}}}\n'
exit 1
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	// A valid Claude credential so the pre-ensureSession auth preflight
	// (issue #746) is a no-op and this test reaches the acpx path it exercises.
	writeValidClaudeCredentials(t, dir)

	spec := StartSpec{
		Bin:        stub,
		Config:     &Config{Agent: "claude"},
		CloneDir:   cloneDir,
		Session:    "agentloop-r-issue-1",
		PromptPath: filepath.Join(workerRunDir, PromptFile),
		OutputPath: filepath.Join(workerRunDir, OutputFile),
		StderrPath: filepath.Join(workerRunDir, StderrFile),
	}
	if runErr := Run(context.Background(), spec); runErr == nil {
		t.Fatal("Run returned nil, want an error from the stub's exit 1")
	}

	// The PV-free worker created no local stderr file: the diagnostics went
	// through the RunStore, not a reopened local path.
	if _, err := os.Stat(spec.StderrPath); !os.IsNotExist(err) {
		t.Errorf("worker wrote a local stderr file at %s (stat err=%v); it should route through the RunStore", spec.StderrPath, err)
	}

	// Assert via the RunStore: the leader's stderr file (base/<RunRef>/stderr)
	// carries both the streamed acpx banner and the appended result-error line.
	ref, err := runstore.ParseRunDir(workerRunDir)
	if err != nil {
		t.Fatalf("ParseRunDir: %v", err)
	}
	leaderStderr := filepath.Join(base, ref.Path(), StderrFile)
	data, err := os.ReadFile(leaderStderr)
	if err != nil {
		t.Fatalf("read leader stderr %s: %v", leaderStderr, err)
	}
	got := string(data)
	if !strings.Contains(got, resultErrorLineHeader) {
		t.Errorf("leader stderr missing result-error header:\n%s", got)
	}
	if !strings.Contains(got, "rate_limit") || !strings.Contains(got, "resets 9:50pm (UTC)") {
		t.Errorf("leader stderr missing the surfaced error summary:\n%s", got)
	}
	if !strings.Contains(got, "agent needs reconnect") {
		t.Errorf("leader stderr missing the streamed acpx banner (stream + diagnostic must share one file):\n%s", got)
	}
	// The worker records the agent that finally ran in its own acpx-config
	// (PutConfig), which a Pod-bound token must allow too.
	if _, err := os.Stat(filepath.Join(base, ref.Path(), AcpxConfigFile)); err != nil {
		t.Errorf("worker's final acpx-config did not reach the leader: %v", err)
	}

	// The acceptance criterion: no dropped diagnostic, no "no such file" WARN.
	if strings.Contains(logBuf.String(), "no such file or directory") {
		t.Errorf("run logged a stderr-write failure against a nonexistent local path:\n%s", logBuf.String())
	}
	if strings.Contains(logBuf.String(), "writing acpx result-error line to stderr failed") {
		t.Errorf("run logged the result-error write-failure WARN:\n%s", logBuf.String())
	}
}

// workerBearer presents the fake worker token of TestRunSurfacesResultErrorToStderrGRPC.
type workerBearer struct{}

func (workerBearer) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer worker-token"}, nil
}

func (workerBearer) RequireTransportSecurity() bool { return false }
