package doctor

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// makeStubBin writes an executable shell stub at dir/name that prints out and
// exits 0. Used to fake acpx/agent binaries during tests without polluting the
// real PATH.
func makeStubBin(t *testing.T, dir, name, out string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	body := "#!/bin/sh\necho " + out + "\n"
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// isolatedPATH scopes exec.LookPath to a temp dir + the resolved paths of a
// short whitelist (git, sh) copied by symlink so the shell stubs still run.
func isolatedPATH(t *testing.T, dir string) {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	// Copy the resolver-side minimum (sh) into dir via symlink so shebang
	// stubs still execute.
	if err := os.Symlink(sh, filepath.Join(dir, "sh")); err != nil && !os.IsExist(err) {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

// isolateAuth clears every forge-token env source so the credential helper
// resolves only what the test sets. Mirrors the helper of the same name in
// internal/gitcred/gitcred_test.go.
func isolateAuth(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"GITHUB_TOKEN", "GH_TOKEN", "GITLAB_TOKEN", "GLAB_TOKEN",
		"GITEA_TOKEN", "BITBUCKET_TOKEN", "FORGE_TOKEN",
	} {
		t.Setenv(k, "")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
}

func TestReportOK(t *testing.T) {
	rep := Report{Results: []Result{{Status: StatusOK}, {Status: StatusSkip}}}
	if !rep.OK() {
		t.Errorf("report with ok+skip should be OK, got %v", rep.OK())
	}
	rep.Results = append(rep.Results, Result{Status: StatusFail})
	if rep.OK() {
		t.Errorf("report with a fail should not be OK, got %v", rep.OK())
	}
}

func TestChecksForProfileFiltersAndSorts(t *testing.T) {
	got := checksForProfile(ProfileScheduler)
	if len(got) == 0 {
		t.Fatal("scheduler profile has no checks")
	}
	// Scheduler must NOT include acpx / agent / path-shadow.
	for _, c := range got {
		switch c.Name {
		case "bin.acpx", "bin.agent", "path.no-shadow":
			t.Errorf("scheduler profile includes worker-only check %s", c.Name)
		}
	}
	// Sorted alphabetically.
	for i := 1; i < len(got); i++ {
		if got[i-1].Name > got[i].Name {
			t.Errorf("checks not sorted: %q > %q", got[i-1].Name, got[i].Name)
		}
	}
}

func TestFormatTextIncludesStatuses(t *testing.T) {
	rep := Report{
		Profile: ProfileWorker,
		Results: []Result{
			{Name: "bin.git", Status: StatusOK, Detail: "/usr/bin/git (git version 2.43)"},
			{Name: "bin.acpx", Status: StatusFail, Err: "acpx not on PATH"},
		},
	}
	out := FormatText(rep)
	if !strings.Contains(out, "profile=worker") {
		t.Errorf("missing profile header: %s", out)
	}
	if !strings.Contains(out, "bin.git") || !strings.Contains(out, "ok") {
		t.Errorf("missing ok row: %s", out)
	}
	if !strings.Contains(out, "bin.acpx") || !strings.Contains(out, "fail") || !strings.Contains(out, "not on PATH") {
		t.Errorf("missing fail row: %s", out)
	}
}

func TestCheckBinPasses(t *testing.T) {
	// git is required in the dev container. Skip cleanly if we're on a system
	// without it; every other check can still run.
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	detail, err := checkBin("git", "--version")(context.Background(), ProfileWorker, Options{})
	if err != nil {
		t.Fatalf("checkBin(git): %v", err)
	}
	if !strings.Contains(detail, "git") {
		t.Errorf("detail should include git binary path, got %q", detail)
	}
}

func TestCheckBinNotFound(t *testing.T) {
	dir := t.TempDir()
	isolatedPATH(t, dir)
	_, err := checkBin("acpx", "--version")(context.Background(), ProfileWorker, Options{})
	if err == nil {
		t.Fatal("expected error when acpx is not on PATH")
	}
	if !strings.Contains(err.Error(), "acpx") || !strings.Contains(err.Error(), "PATH") {
		t.Errorf("error message should name the missing binary and PATH, got %q", err)
	}
}

func TestCheckBinNotExecutable(t *testing.T) {
	dir := t.TempDir()
	isolatedPATH(t, dir)
	// Non-executable file: LookPath skips it, so we get "not on PATH".
	// The interesting case is a file that LookPath returns but which loses
	// its exec bit — simulate by dropping perm mid-lookup.
	path := filepath.Join(dir, "acpx")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho stub\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := checkBin("acpx", "--version")(context.Background(), ProfileWorker, Options{})
	if err == nil {
		t.Fatal("expected error for non-executable acpx")
	}
}

func TestCheckAgentBinsMissing(t *testing.T) {
	dir := t.TempDir()
	isolatedPATH(t, dir)
	_, err := checkAgentBins(context.Background(), ProfileWorker, Options{Agents: []string{"claude"}})
	if err == nil {
		t.Fatal("expected error when claude is not on PATH")
	}
	if !strings.Contains(err.Error(), "claude") {
		t.Errorf("error should name claude, got %q", err)
	}
}

func TestCheckAgentBinsOK(t *testing.T) {
	dir := t.TempDir()
	makeStubBin(t, dir, "claude", "claude 1.0")
	isolatedPATH(t, dir)
	detail, err := checkAgentBins(context.Background(), ProfileWorker, Options{Agents: []string{"claude"}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(detail, "claude=") {
		t.Errorf("detail should list resolved paths, got %q", detail)
	}
}

func TestCheckAgentBinsEmptyList(t *testing.T) {
	detail, err := checkAgentBins(context.Background(), ProfileWorker, Options{})
	if err != nil {
		t.Fatalf("empty agents list must not error: %v", err)
	}
	if !strings.Contains(detail, "no agents") {
		t.Errorf("expected skip-shaped detail, got %q", detail)
	}
}

func TestCheckToolBinsMissingAggregates(t *testing.T) {
	dir := t.TempDir()
	makeStubBin(t, dir, "grep", "grep 1.0")
	isolatedPATH(t, dir)
	_, err := checkToolBins(context.Background(), ProfileWorker, Options{
		Tools: []string{"grep", "rg", "fd"},
	})
	if err == nil {
		t.Fatal("expected error when tools are missing")
	}
	// Both missing tools must be named in the same message so operators fix
	// them in one pass.
	if !strings.Contains(err.Error(), "rg") || !strings.Contains(err.Error(), "fd") {
		t.Errorf("error should aggregate every missing tool, got %q", err)
	}
	if strings.Contains(err.Error(), "grep,") || strings.Contains(err.Error(), ", grep") {
		t.Errorf("error should not name resolved tools, got %q", err)
	}
}

func TestCheckToolBinsOK(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"grep", "rg", "fd"} {
		makeStubBin(t, dir, name, name)
	}
	isolatedPATH(t, dir)
	detail, err := checkToolBins(context.Background(), ProfileWorker, Options{
		Tools: []string{"grep", "rg", "fd"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(detail, "grep=") || !strings.Contains(detail, "rg=") || !strings.Contains(detail, "fd=") {
		t.Errorf("detail should list every resolved tool, got %q", detail)
	}
}

func TestCheckToolBinsEmptyList(t *testing.T) {
	detail, err := checkToolBins(context.Background(), ProfileWorker, Options{})
	if err != nil {
		t.Fatalf("empty tools list must not error: %v", err)
	}
	if !strings.Contains(detail, "no tools") {
		t.Errorf("expected skip-shaped detail, got %q", detail)
	}
}

func TestDefaultToolsCoversNamedContract(t *testing.T) {
	// The issue names these tools explicitly; the default list must carry at
	// least each of them. The hook runner is expressed as a "prek|pre-commit"
	// alternative group so an image shipping either binary satisfies it.
	want := []string{"gh", "rg", "fd", "grep", "ls", "find", "prek|pre-commit", "clickhouse-client", "grpcurl"}
	got := DefaultTools()
	have := make(map[string]bool, len(got))
	for _, name := range got {
		have[name] = true
	}
	for _, name := range want {
		if !have[name] {
			t.Errorf("DefaultTools missing %q; got %v", name, got)
		}
	}
}

func TestCheckToolBinsAlternativeGroup(t *testing.T) {
	// A "prek|pre-commit" entry passes when either alternative is on PATH and
	// fails only when neither is. This proves an image that ships prek instead
	// of Python's pre-commit still satisfies the contract.
	cases := []struct {
		name    string
		present []string // stub binaries to place on the isolated PATH
		wantOK  bool
	}{
		{name: "only prek", present: []string{"prek"}, wantOK: true},
		{name: "only pre-commit", present: []string{"pre-commit"}, wantOK: true},
		{name: "both", present: []string{"prek", "pre-commit"}, wantOK: true},
		{name: "neither", present: nil, wantOK: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range tc.present {
				makeStubBin(t, dir, name, name)
			}
			isolatedPATH(t, dir)
			detail, err := checkToolBins(context.Background(), ProfileWorker, Options{
				Tools: []string{"prek|pre-commit"},
			})
			if tc.wantOK {
				if err != nil {
					t.Fatalf("expected pass, got error: %v", err)
				}
				if !strings.Contains(detail, "prek|pre-commit=") {
					t.Errorf("detail should report the resolved group, got %q", detail)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected failure when neither alternative resolves, got detail %q", detail)
			}
			if !strings.Contains(err.Error(), "prek|pre-commit") {
				t.Errorf("error should name the pipe-joined group, got %q", err)
			}
		})
	}
}

func TestCheckCredentialHelperOK(t *testing.T) {
	isolateAuth(t)
	t.Setenv("GITHUB_TOKEN", "secret-token")
	detail, err := checkCredentialHelper(context.Background(), ProfileWorker, Options{Hosts: []string{"github.com"}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(detail, "github.com=ok") {
		t.Errorf("detail should confirm each host, got %q", detail)
	}
}

func TestCheckCredentialHelperMissingToken(t *testing.T) {
	isolateAuth(t)
	_, err := checkCredentialHelper(context.Background(), ProfileWorker, Options{Hosts: []string{"github.com"}})
	if err == nil {
		t.Fatal("expected error when no token is configured for github.com")
	}
	if !strings.Contains(err.Error(), "github.com") {
		t.Errorf("error should name the host, got %q", err)
	}
}

func TestCheckCredentialHelperCIUsesFakeToken(t *testing.T) {
	isolateAuth(t)
	// No real token — the ci profile must still succeed by injecting one.
	detail, err := checkCredentialHelper(context.Background(), ProfileCI, Options{Hosts: []string{"github.com"}})
	if err != nil {
		t.Fatalf("ci profile should inject a fake token: %v", err)
	}
	if !strings.Contains(detail, "github.com=ok") {
		t.Errorf("detail should confirm each host, got %q", detail)
	}
	// The injection must be cleaned up.
	if v := os.Getenv("FORGE_TOKEN"); v != "" {
		t.Errorf("FORGE_TOKEN should be restored, got %q", v)
	}
}

// isolateWorkerEnv points the ServiceAccount token path at a missing file and
// clears every leader-only env var, so checkWorkerIsolation sees a clean worker.
func isolateWorkerEnv(t *testing.T) {
	t.Helper()
	old := serviceAccountTokenPath
	serviceAccountTokenPath = filepath.Join(t.TempDir(), "no-token")
	t.Cleanup(func() { serviceAccountTokenPath = old })
	for _, k := range leaderOnlyEnvSet(os.Environ()) {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCheckWorkerIsolationClean(t *testing.T) {
	isolateWorkerEnv(t)
	if _, err := checkWorkerIsolation(context.Background(), ProfileWorker, Options{}); err != nil {
		t.Fatalf("clean worker flagged: %v", err)
	}
}

func TestCheckWorkerIsolationServiceAccountToken(t *testing.T) {
	isolateWorkerEnv(t)
	if err := os.WriteFile(serviceAccountTokenPath, []byte("token"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := checkWorkerIsolation(context.Background(), ProfileWorker, Options{})
	if err == nil || !strings.Contains(err.Error(), "ServiceAccount token") {
		t.Fatalf("mounted token not flagged: %v", err)
	}
}

func TestCheckWorkerIsolationLeaderEnv(t *testing.T) {
	isolateWorkerEnv(t)
	// Present but empty still counts: the template wires the leader's Secret in.
	t.Setenv("AGENTLOOP_TOKEN_ENC_KEY", "")
	t.Setenv("CLICKHOUSE_DSN", "clickhouse://x")
	_, err := checkWorkerIsolation(context.Background(), ProfileWorker, Options{})
	if err == nil {
		t.Fatal("leader-only env not flagged")
	}
	for _, k := range []string{"AGENTLOOP_TOKEN_ENC_KEY", "CLICKHOUSE_DSN"} {
		if !strings.Contains(err.Error(), k) {
			t.Errorf("error should name %s, got %q", k, err)
		}
	}
}

func TestLeaderOnlyEnvSetMatchesAdminTokenSuffix(t *testing.T) {
	got := leaderOnlyEnvSet([]string{
		"HOME=/home/agentloop",
		"GITHUB_TOKEN=ghp_x",
		"CODEBERG_ADMIN_TOKEN=x",
		"SOPS_AGE_KEY=AGE-SECRET-KEY-x",
		"GITHUB_ADMIN_TOKEN=",
		"OTEL_CLICKHOUSE_PASSWORD=x",
	})
	want := []string{"CODEBERG_ADMIN_TOKEN", "GITHUB_ADMIN_TOKEN", "SOPS_AGE_KEY"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("leaderOnlyEnvSet = %v, want %v (GITHUB_TOKEN and the worker's own OTEL_CLICKHOUSE_PASSWORD are allowed)", got, want)
	}
}

func TestWorkerIsolationOnlyInWorkerProfile(t *testing.T) {
	for _, p := range []Profile{ProfileScheduler, ProfileCI} {
		for _, c := range checksForProfile(p) {
			if c.Name == "isolation.worker" {
				t.Errorf("profile %s includes isolation.worker; the leader legitimately holds these", p)
			}
		}
	}
}

func TestCheckRequiredEnvMissing(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	_, err := checkRequiredEnv(context.Background(), ProfileWorker, Options{})
	if err == nil {
		t.Fatal("expected error when HOME and XDG_CACHE_HOME are unset")
	}
	if !strings.Contains(err.Error(), "HOME") || !strings.Contains(err.Error(), "XDG_CACHE_HOME") {
		t.Errorf("error should list all missing vars, got %q", err)
	}
}

func TestCheckRequiredEnvPresent(t *testing.T) {
	t.Setenv("HOME", "/tmp/home")
	t.Setenv("XDG_CACHE_HOME", "/tmp/cache")
	detail, err := checkRequiredEnv(context.Background(), ProfileWorker, Options{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(detail, "HOME=") || !strings.Contains(detail, "XDG_CACHE_HOME=") {
		t.Errorf("detail should include env values, got %q", detail)
	}
}

func TestCheckMountWritableOK(t *testing.T) {
	dir := t.TempDir()
	detail, err := checkMountWritable(context.Background(), ProfileWorker, Options{HomeDir: dir})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(detail, "writable") {
		t.Errorf("detail should say writable, got %q", detail)
	}
}

func TestCheckMountWritableReadOnly(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	// Running the test suite as root will still succeed here — root bypasses
	// perm checks — so skip in that case rather than write a flaky test.
	if os.Geteuid() == 0 {
		t.Skip("root bypasses mode-based writability")
	}
	_, err := checkMountWritable(context.Background(), ProfileWorker, Options{HomeDir: dir})
	if err == nil {
		t.Fatal("expected error for a read-only home dir")
	}
}

func TestCheckPathNoShadowFlagsMutableDir(t *testing.T) {
	// Simulate #597 exactly: a mutable /data/bin at the front of PATH, an
	// image /usr/bin behind it, and acpx resolving to the mutable copy.
	tmp := t.TempDir()
	mutable := filepath.Join(tmp, "data", "bin")
	baked := filepath.Join(tmp, "usr", "bin")
	makeStubBin(t, mutable, "acpx", "mutable-copy")
	makeStubBin(t, baked, "acpx", "baked-copy")
	// git must resolve too, or bin.git will fail elsewhere; here we just
	// want to prove the shadow check catches acpx.
	makeStubBin(t, baked, "git", "git")
	t.Setenv("PATH", mutable+string(os.PathListSeparator)+baked)

	_, err := checkPathNoShadow(context.Background(), ProfileWorker, Options{
		Agents:      nil,
		ShadowRoots: []string{mutable},
	})
	if err == nil {
		t.Fatal("expected shadow-check to fail when acpx resolves under the mutable dir")
	}
	if !strings.Contains(err.Error(), "acpx") {
		t.Errorf("error should name the offending binary, got %q", err)
	}
}

func TestCheckPathNoShadowIgnoresBakedIn(t *testing.T) {
	tmp := t.TempDir()
	mutable := filepath.Join(tmp, "data", "bin")
	baked := filepath.Join(tmp, "usr", "bin")
	// Only the baked-in copy exists — mutable is empty, so it does not
	// shadow anything.
	if err := os.MkdirAll(mutable, 0o755); err != nil {
		t.Fatal(err)
	}
	makeStubBin(t, baked, "acpx", "baked-copy")
	makeStubBin(t, baked, "git", "git")
	t.Setenv("PATH", mutable+string(os.PathListSeparator)+baked)

	detail, err := checkPathNoShadow(context.Background(), ProfileWorker, Options{
		ShadowRoots: []string{mutable},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(detail, "no required binary") {
		t.Errorf("expected pass-shaped detail, got %q", detail)
	}
}

func TestRunWorkerProfileReportsAllChecks(t *testing.T) {
	// Everything under one temp dir, PATH scoped to it, so the report is
	// deterministic.
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	makeStubBin(t, binDir, "acpx", "acpx 0.10.0")
	makeStubBin(t, binDir, "claude", "claude 1.0")
	// Real git — symlink it in so bin.git can still run.
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	if err := os.Symlink(gitPath, filepath.Join(binDir, "git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/bin/sh", filepath.Join(binDir, "sh")); err != nil && !os.IsExist(err) {
		t.Fatal(err)
	}
	// A stub agentloop that responds to `version`.
	agentloopBin := makeStubBin(t, binDir, "agentloop", "agentloop v-test")
	t.Setenv("PATH", binDir)
	isolateAuth(t)
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(tmp, "cache"))
	if err := os.MkdirAll(os.Getenv("XDG_CACHE_HOME"), 0o755); err != nil {
		t.Fatal(err)
	}
	rep := Run(context.Background(), ProfileCI, Options{
		Hosts:        []string{"github.com"},
		Agents:       []string{"claude"},
		HomeDir:      tmp,
		AgentloopBin: agentloopBin,
	})
	if !rep.OK() {
		for _, r := range rep.Results {
			if r.Status == StatusFail {
				t.Errorf("check %s failed: %s", r.Name, r.Err)
			}
		}
	}
	// Report must be stable across invocations.
	b1, _ := json.Marshal(rep)
	rep2 := Run(context.Background(), ProfileCI, Options{
		Hosts:        []string{"github.com"},
		Agents:       []string{"claude"},
		HomeDir:      tmp,
		AgentloopBin: agentloopBin,
	})
	b2, _ := json.Marshal(rep2)
	// Elapsed values will differ; compare names + statuses only.
	sameShape := func(a, b Report) bool {
		if len(a.Results) != len(b.Results) {
			return false
		}
		for i := range a.Results {
			if a.Results[i].Name != b.Results[i].Name || a.Results[i].Status != b.Results[i].Status {
				return false
			}
		}
		return true
	}
	if !sameShape(rep, rep2) {
		t.Errorf("report shape not stable:\n%s\nvs\n%s", b1, b2)
	}
}
