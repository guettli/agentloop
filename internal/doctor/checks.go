package doctor

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/gitcred"
)

// Check is one named assertion. Profiles is the set of profiles that include
// this check; the runner uses it to filter the catalogue. runFn returns
// (detail, error) — a non-nil error becomes StatusFail with the error message,
// a nil error with a detail becomes StatusOK with that detail line.
type Check struct {
	Name     string
	Profiles map[Profile]struct{}
	runFn    func(ctx context.Context, p Profile, opts Options) (detail string, err error)
}

// run is the wrapper that turns a runFn into a Result, timing it and mapping
// nil/non-nil errors into Status values.
func (c Check) run(ctx context.Context, p Profile, opts Options) Result {
	start := time.Now()
	detail, err := c.runFn(ctx, p, opts)
	elapsed := time.Since(start).Round(time.Millisecond).String()
	res := Result{Name: c.Name, Elapsed: elapsed, Detail: detail}
	if err != nil {
		res.Status = StatusFail
		res.Err = err.Error()
		return res
	}
	res.Status = StatusOK
	return res
}

// inProfiles is a convenience so the catalogue reads compactly.
func inProfiles(ps ...Profile) map[Profile]struct{} {
	m := make(map[Profile]struct{}, len(ps))
	for _, p := range ps {
		m[p] = struct{}{}
	}
	return m
}

// catalogue is the fixed, canonical list of doctor checks. Adding a check
// means appending here and (if the check needs input) adding a field to
// Options.
var catalogue = []Check{
	{
		Name:     "bin.git",
		Profiles: inProfiles(ProfileWorker, ProfileScheduler, ProfileCI),
		runFn:    checkBin("git", "--version"),
	},
	{
		Name:     "bin.acpx",
		Profiles: inProfiles(ProfileWorker, ProfileCI),
		runFn:    checkBin("acpx", "--version"),
	},
	{
		Name:     "bin.agentloop",
		Profiles: inProfiles(ProfileWorker, ProfileScheduler, ProfileCI),
		runFn:    checkAgentloopBin,
	},
	{
		Name:     "bin.agent",
		Profiles: inProfiles(ProfileWorker, ProfileCI),
		runFn:    checkAgentBins,
	},
	{
		Name:     "bin.tools",
		Profiles: inProfiles(ProfileWorker, ProfileCI),
		runFn:    checkToolBins,
	},
	{
		Name:     "git.credential-helper",
		Profiles: inProfiles(ProfileWorker, ProfileScheduler, ProfileCI),
		runFn:    checkCredentialHelper,
	},
	{
		Name:     "env.required",
		Profiles: inProfiles(ProfileWorker, ProfileScheduler, ProfileCI),
		runFn:    checkRequiredEnv,
	},
	{
		Name:     "mount.writable",
		Profiles: inProfiles(ProfileWorker, ProfileScheduler, ProfileCI),
		runFn:    checkMountWritable,
	},
	{
		Name:     "isolation.worker",
		Profiles: inProfiles(ProfileWorker),
		runFn:    checkWorkerIsolation,
	},
	{
		Name:     "path.no-shadow",
		Profiles: inProfiles(ProfileWorker, ProfileCI),
		runFn:    checkPathNoShadow,
	},
}

// checkBin returns a check that asserts `bin versionArg` resolves on PATH and
// exits 0. The resolved path is included in the detail line.
func checkBin(bin, versionArg string) func(context.Context, Profile, Options) (string, error) {
	return func(ctx context.Context, _ Profile, _ Options) (string, error) {
		path, err := exec.LookPath(bin)
		if err != nil {
			return "", fmt.Errorf("%s not on PATH: %w", bin, err)
		}
		info, err := os.Stat(path)
		if err != nil {
			return "", fmt.Errorf("%s resolved to %s but stat failed: %w", bin, path, err)
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("%s resolved to %s: not a regular file", bin, path)
		}
		if info.Mode().Perm()&0o111 == 0 {
			return "", fmt.Errorf("%s resolved to %s: not executable (mode %o)", bin, path, info.Mode().Perm())
		}
		out, err := exec.CommandContext(ctx, path, versionArg).CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("%s %s failed: %w\n%s", path, versionArg, err, strings.TrimSpace(string(out)))
		}
		first := strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0]
		return fmt.Sprintf("%s (%s)", path, first), nil
	}
}

// checkAgentloopBin proves the agentloop binary running the check is itself
// executable (`agentloop version` exits 0). This catches the loader-mismatch
// class of breakage: an injected binary that resolves fine but crashes at
// startup because the container's dynamic linker cannot load it.
func checkAgentloopBin(ctx context.Context, _ Profile, opts Options) (string, error) {
	path := opts.AgentloopBin
	if path == "" {
		exe, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("os.Executable: %w", err)
		}
		path = exe
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s: not a regular file", path)
	}
	out, err := exec.CommandContext(ctx, path, "version").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s version failed: %w\n%s", path, err, strings.TrimSpace(string(out)))
	}
	first := strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0]
	return fmt.Sprintf("%s (%s)", path, first), nil
}

// checkAgentBins asserts every name in opts.Agents resolves on PATH and is
// executable. The launch probe (--version) is skipped: agent CLIs have wildly
// inconsistent version flags (claude has --version, codex has -V, gemini has
// version), and running them can also trigger a network call at startup.
// LookPath + executable-file assertion is enough to prove the acpx invocation
// will not fail with "executable file not found in $PATH".
func checkAgentBins(_ context.Context, _ Profile, opts Options) (string, error) {
	if len(opts.Agents) == 0 {
		return "no agents to check (pass --agent to enable)", nil
	}
	var resolved []string
	for _, name := range opts.Agents {
		path, err := exec.LookPath(name)
		if err != nil {
			return "", fmt.Errorf("agent CLI %q not on PATH: %w", name, err)
		}
		info, err := os.Stat(path)
		if err != nil {
			return "", fmt.Errorf("agent CLI %q resolved to %s but stat failed: %w", name, path, err)
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			return "", fmt.Errorf("agent CLI %q at %s is not an executable regular file", name, path)
		}
		resolved = append(resolved, name+"="+path)
	}
	return strings.Join(resolved, " "), nil
}

// checkToolBins asserts every name in opts.Tools resolves on PATH and is
// executable. This is the guard for the "agent shells out to grep/rg/gh/…
// and gets ENOENT" failure mode — the worker's own preflight uses the same
// list (see runissue.workerPreflight) so the contract stays in one place.
// Missing tools are aggregated into one error so operators fix them in a
// single pass rather than one restart per binary.
//
// An entry may name alternatives joined by "|" (e.g. "prek|pre-commit"): the
// entry is satisfied when any one alternative resolves as an executable
// regular file, and only reported missing (under its pipe-joined name) when
// none do.
func checkToolBins(_ context.Context, _ Profile, opts Options) (string, error) {
	if len(opts.Tools) == 0 {
		return "no tools to check (pass --tool to enable)", nil
	}
	var resolved, missing []string
	for _, name := range opts.Tools {
		if path, ok := resolveToolAlternative(name); ok {
			resolved = append(resolved, name+"="+path)
			continue
		}
		missing = append(missing, name)
	}
	if len(missing) > 0 {
		return "", fmt.Errorf("basic tools not found on PATH: %s", strings.Join(missing, ", "))
	}
	return strings.Join(resolved, " "), nil
}

// resolveToolAlternative resolves a tool entry, which may name "|"-joined
// alternatives, to the path of the first alternative that is on PATH as an
// executable regular file. It returns ("", false) when no alternative resolves.
// missingBasicTools in the worker preflight mirrors this logic.
func resolveToolAlternative(entry string) (string, bool) {
	for _, name := range strings.Split(entry, "|") {
		path, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			continue
		}
		return path, true
	}
	return "", false
}

// checkCredentialHelper is the single most important assertion: it proves the
// git credential helper installed into every clone actually returns a
// non-empty credential for each host, using the same code path git triggers on
// push. It re-uses internal/gitcred.Run directly so a broken PATH (which is
// what triggered #597) is not the assertion under test — the assertion is that
// the resolver returns a token.
//
// Under ProfileCI a marker token (AGENTLOOP_DOCTOR_FAKE_TOKEN) is set for the
// duration of the check so an unauthenticated CI runner still exercises the
// resolver. Under worker/scheduler the check requires a real token.
func checkCredentialHelper(_ context.Context, p Profile, opts Options) (string, error) {
	if len(opts.Hosts) == 0 {
		return "no hosts to check (pass --host to enable)", nil
	}
	// Under CI: force a marker token via FORGE_TOKEN so gitcred.Run has
	// something to return. We swap the env for the duration of the check
	// and restore it on exit.
	if p == ProfileCI {
		prev, ok := os.LookupEnv("FORGE_TOKEN")
		if err := os.Setenv("FORGE_TOKEN", "AGENTLOOP_DOCTOR_FAKE_TOKEN"); err != nil {
			return "", fmt.Errorf("set FORGE_TOKEN for ci probe: %w", err)
		}
		defer func() {
			if ok {
				_ = os.Setenv("FORGE_TOKEN", prev)
				return
			}
			_ = os.Unsetenv("FORGE_TOKEN")
		}()
	}
	var results []string
	for _, host := range opts.Hosts {
		var out bytes.Buffer
		in := strings.NewReader("protocol=https\nhost=" + host + "\n\n")
		if err := gitcred.Run("get", in, &out); err != nil {
			return "", fmt.Errorf("gitcred.Run get %s: %w", host, err)
		}
		reply := out.String()
		if !strings.Contains(reply, "username=") || !strings.Contains(reply, "password=") {
			return "", fmt.Errorf("credential helper returned no credential for %s (got %q) — is the forge token env var set?", host, reply)
		}
		results = append(results, host+"=ok")
	}
	return strings.Join(results, " "), nil
}

// checkRequiredEnv asserts HOME and XDG_CACHE_HOME are set. Both are set
// explicitly on the worker container in the shipped PodSpec; a missing value
// means the PodSpec has been mangled.
func checkRequiredEnv(_ context.Context, _ Profile, _ Options) (string, error) {
	required := []string{"HOME", "XDG_CACHE_HOME"}
	var missing []string
	var have []string
	for _, k := range required {
		v := os.Getenv(k)
		if v == "" {
			missing = append(missing, k)
			continue
		}
		have = append(have, k+"="+v)
	}
	if len(missing) > 0 {
		return "", fmt.Errorf("required env vars unset: %s", strings.Join(missing, ", "))
	}
	return strings.Join(have, " "), nil
}

// serviceAccountTokenPath is where the kubelet mounts a Pod's ServiceAccount
// token. A var so tests can point it at a temp file.
var serviceAccountTokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token"

// leaderOnlyEnv are env vars only the daemon may hold. A worker runs an
// untrusted agent, so any of these in its environment is a leak (issue #1541):
// AGENTLOOP_TOKEN_ENC_KEY decrypts every Web UI user's stored forge token,
// AGENTLOOP_WEBHOOK_SECRET forges webhook deliveries, the bootstrap tokens log
// into the Web UI/API, CLICKHOUSE_DSN / CLICKHOUSE_PASSWORD read every tenant's
// telemetry, SOPS_AGE_KEY decrypts a gitops repo's secrets, and MODEL_PROXY_API_KEY is
// the provider key the model proxy keeps out of workers (#1585). Any name ending
// in leaderOnlyEnvSuffix is also leader-only (see leaderOnlyEnvSet).
var leaderOnlyEnv = []string{
	"AGENTLOOP_TOKEN_ENC_KEY",
	"AGENTLOOP_WEBHOOK_SECRET",
	"AGENTLOOP_BOOTSTRAP_TOKENS",
	"AGENTLOOP_BOOTSTRAP_TOKENS_FILE",
	"CLICKHOUSE_DSN",
	"CLICKHOUSE_PASSWORD",
	"SOPS_AGE_KEY",
	"MODEL_PROXY_API_KEY",
}

// leaderOnlyEnvSuffix matches the project-admin forge tokens
// (GITHUB_ADMIN_TOKEN, GITEA_ADMIN_TOKEN, GITLAB_ADMIN_TOKEN, FORGE_ADMIN_TOKEN;
// internal/auth AdminTokenForDomain) and any future one named the same way.
const leaderOnlyEnvSuffix = "_ADMIN_TOKEN"

// leaderOnlyEnvSet returns the leader-only names present in environ
// (os.Environ format), sorted.
func leaderOnlyEnvSet(environ []string) []string {
	var found []string
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasSuffix(k, leaderOnlyEnvSuffix) || slices.Contains(leaderOnlyEnv, k) {
			found = append(found, k)
		}
	}
	slices.Sort(found)
	return found
}

// checkWorkerIsolation asserts the worker holds no ServiceAccount token and
// none of leaderOnlyEnv. Both usually mean the worker Pod template loads the
// leader's Secret with envFrom or names the leader's ServiceAccount.
func checkWorkerIsolation(_ context.Context, _ Profile, _ Options) (string, error) {
	var problems []string
	if _, err := os.Stat(serviceAccountTokenPath); err == nil {
		problems = append(problems, "a ServiceAccount token is mounted at "+serviceAccountTokenPath+" (set automountServiceAccountToken: false)")
	}
	leaked := leaderOnlyEnvSet(os.Environ())
	if len(leaked) > 0 {
		problems = append(problems, "leader-only env vars are set: "+strings.Join(leaked, ", ")+" (do not envFrom the leader's Secret in the worker template)")
	}
	if len(problems) > 0 {
		return "", fmt.Errorf("worker is not isolated from the leader: %s", strings.Join(problems, "; "))
	}
	return "no ServiceAccount token, no leader-only env", nil
}

// checkMountWritable asserts opts.HomeDir (defaulting to $HOME) is writable by
// the effective uid — we create and remove a marker file. If HOME is
// non-existent or read-only the worker cannot write acpx's session store, and
// the run would fail cryptically later.
func checkMountWritable(_ context.Context, _ Profile, opts Options) (string, error) {
	dir := opts.HomeDir
	if dir == "" {
		dir = os.Getenv("HOME")
	}
	if dir == "" {
		return "", fmt.Errorf("no home directory to probe (HOME unset, no --home)")
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", dir, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", dir)
	}
	f, err := os.CreateTemp(dir, ".agentloop-doctor-*.probe")
	if err != nil {
		return "", fmt.Errorf("write probe in %s: %w", dir, err)
	}
	name := f.Name()
	_ = f.Close()
	if err := os.Remove(name); err != nil {
		return "", fmt.Errorf("remove probe %s: %w", name, err)
	}
	return fmt.Sprintf("%s writable", dir), nil
}

// checkPathNoShadow asserts that for every binary named in the required set,
// the directory that resolves it does NOT sit under any of opts.ShadowRoots.
// The required set is git, acpx, agentloop (from AgentloopBin or PATH), plus
// every agent in opts.Agents. This is the direct guard for #597: a mutable
// /data/bin at the front of PATH that resolved binaries incorrectly.
func checkPathNoShadow(_ context.Context, p Profile, opts Options) (string, error) {
	if len(opts.ShadowRoots) == 0 {
		return "no shadow roots configured (pass --shadow-root to enable)", nil
	}
	required := []string{"git"}
	if p == ProfileWorker || p == ProfileCI {
		required = append(required, "acpx")
		required = append(required, opts.Agents...)
	}
	var offenders []string
	for _, name := range required {
		path, err := exec.LookPath(name)
		if err != nil {
			// Not resolvable at all — bin.<name> already covers that. Skip
			// here so we do not double-report the same failure.
			continue
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			abs = path
		}
		for _, root := range opts.ShadowRoots {
			rootAbs, err := filepath.Abs(root)
			if err != nil {
				rootAbs = root
			}
			if pathIsUnder(abs, rootAbs) {
				offenders = append(offenders, fmt.Sprintf("%s resolves to %s under shadow root %s", name, abs, rootAbs))
			}
		}
	}
	if len(offenders) > 0 {
		return "", fmt.Errorf("PATH shadowing detected: %s", strings.Join(offenders, "; "))
	}
	return fmt.Sprintf("no required binary resolves under %s", strings.Join(opts.ShadowRoots, ", ")), nil
}

// pathIsUnder reports whether p sits under (or equals) root, in the
// filepath-cleaned sense. Both arguments are treated as already-absolute.
func pathIsUnder(p, root string) bool {
	p = filepath.Clean(p)
	root = filepath.Clean(root)
	if p == root {
		return true
	}
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return !strings.HasPrefix(rel, "..")
}
