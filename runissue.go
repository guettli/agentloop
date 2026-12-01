package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/clone"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/doctor"
	"github.com/guettli/agentloop/internal/envsnap"
	"github.com/guettli/agentloop/internal/gitcred"
	"github.com/guettli/agentloop/internal/meminfo"
	"github.com/guettli/agentloop/internal/runstore"
	"github.com/guettli/agentloop/internal/sessionsnap"
)

// preflightErrorKind is the error.data.errorKind tag ParseResult observes on
// output.json when preflight fails. It lets the loop runner (and the Web UI,
// once #602 lands) tell "the worker's environment was broken before the agent
// ever started" apart from "the agent produced a normal failure".
const preflightErrorKind = "worker_preflight_failed"

// capabilityProbeErrorKind tags a preflight that failed on one of the repo's own
// capability probes (Config.PreflightCommands) rather than on the worker's
// generic checks. The probes are the same for every issue of the loop, so the
// loop runner parks the whole loop on this kind instead of escalating each issue
// in turn (issue #1481); the generic preflightErrorKind keeps its per-issue infra
// routing because it also covers transient faults (a credential restore's gRPC
// hiccup). Ends in _preflight_failed so the docs/alerting advice to alert on the
// specific *_preflight_failed kinds of agentloop_run_failures covers it.
const capabilityProbeErrorKind = "capability_probe_preflight_failed"

// capabilityProbeError is the error runPreflightCommands returns, so the worker
// can stage capabilityProbeErrorKind for it and nothing else.
type capabilityProbeError struct{ msg string }

func (e *capabilityProbeError) Error() string { return e.msg }

// requiredBasicToolsFn returns the list of basic CLI tools workerPreflight
// asserts on PATH. Held as a func var (not a const list) so tests running on
// a CI runner that does not carry the full contract can swap in a shorter
// list — production always uses doctor.DefaultTools.
var requiredBasicToolsFn = doctor.DefaultTools

// preflightExitCode is the non-zero exit code the worker returns after a
// preflight failure. Distinct from acpx's own non-zero codes so operators can
// grep for it in Job logs.
const preflightExitCode = 78

// newRunIssueCmd is the foreground worker mode used inside per-issue Pods
// created by the Kubernetes JobDispatcher (internal/k8s.JobDispatcher.Start).
//
// The worker reads the acpx-config that the leader copied alongside the
// prompt — or, when --acpx-config is omitted, falls back to the loop's own
// acpx-config — and invokes acpx synchronously: the worker process IS the
// agent's parent and exits when acpx exits, so the Job's status is the lock's
// liveness signal.
//
// Forge tokens and agent CLI credentials are mounted into the Pod by the
// Job template (Secret envFrom / volumeMounts), not passed from the leader,
// so there is no auth-handover step here.
//
// Before invoking acpx the worker runs a preflight (workerPreflight) that
// verifies git is installed, the agentloop binary path resolves, and the
// per-clone credential.helper points at a file that actually exists on this
// Pod. A failure writes a structured JSON-RPC error message to --output and
// exits with preflightExitCode — the loop runner then reads output.json and
// escalates the issue with the specific reason rather than looping on the
// "empty output" watchdog restart the way issue #597 did.
func newRunIssueCmd() *cobra.Command {
	var (
		acpxConfigPath string
		issueNumber    int
		session        string
		cloneDir       string
		promptPath     string
		outputPath     string
		stderrPath     string
		repoURL        string
		headBranch     string
		credHelper     string
		preflightCmds  []string
	)
	cmd := &cobra.Command{
		Use:           "run-issue",
		Short:         "Run one agent invocation foreground (used by the Kubernetes worker Pod)",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if issueNumber <= 0 {
				return fmt.Errorf("--issue is required and must be > 0")
			}
			// Record the container's peak RSS on the way out so an OOM — or a
			// near-miss cAdvisor's ~60s sampling never caught — is explainable
			// after the fact, and so worker memory limits can be sized from real
			// peaks (issue #1175). The kernel keeps memory.peak current right up
			// to a cgroup OOM kill, so the common case where the OOM killer takes
			// the acpx child (not this parent process) still leaves a record
			// here. Best-effort and swallowed: a diagnostic must never flip the
			// run outcome. os.Exit paths (preflight) skip defers by design, but
			// nothing has run at that point so there is no peak worth logging.
			defer logPeakRSS()
			// The worker routes all worker-visible file I/O over gRPC to the
			// leader's RunStore (issue #1089). The dispatcher sets the endpoint
			// and the file with the Pod-bound token (#1540), the only
			// credential the RunStore accepts.
			tokenFile := os.Getenv("RUNSTORE_TOKEN_FILE")
			if tokenFile == "" {
				return fmt.Errorf("RUNSTORE_TOKEN_FILE is not set: the worker needs its Pod-bound RunStore token (#1540)")
			}
			store, err := runstore.New(runstore.Config{
				Endpoint:  os.Getenv("RUNSTORE_ENDPOINT"),
				TokenFile: tokenFile,
			})
			if err != nil {
				return err
			}
			agent.SetStore(store)
			if session == "" || cloneDir == "" || promptPath == "" || outputPath == "" || stderrPath == "" {
				err := fmt.Errorf("--session, --clone-dir, --prompt, --output and --stderr are all required")
				if outputPath != "" {
					_ = writePreflightFailure(outputPath, stderrPath, err)
				}
				return err
			}
			// The PV-free worker clones the repo fresh from the forge itself
			// (issue #1089); the leader no longer pre-seeds a clone on a shared
			// volume. A fresh clone is always at the branch's forge tip, so none
			// of the leader's stale-clone syncing is needed here — just the same
			// push-auth (credential helper) and pre-commit setup the leader used
			// to install before dispatch.
			if repoURL == "" || headBranch == "" || credHelper == "" {
				err := fmt.Errorf("--repo-url, --head-branch and --git-credential-helper are required")
				if wErr := writePreflightFailure(outputPath, stderrPath, err); wErr != nil {
					fmt.Fprintf(os.Stderr, "run-issue: write preflight failure: %v\n", wErr)
				}
				return err
			}
			if err := prepareWorkerClone(cmd.Context(), repoURL, headBranch, cloneDir, credHelper); err != nil {
				if wErr := writePreflightFailure(outputPath, stderrPath, err); wErr != nil {
					fmt.Fprintf(os.Stderr, "run-issue: write preflight failure: %v\n", wErr)
				}
				os.Exit(preflightExitCode)
			}
			// Provision the local toolchain (task/golangci-lint/deadcode/prek) so
			// an agent working on this repo can reproduce the CI `task check`
			// gate before pushing (issue #1216). Best-effort: a repo without the
			// script, or a flaky install, is a logged no-op — never a preflight
			// failure.
			// Forge token from the leader (#1623): git asks for it per operation
			// via the credential helper, gh per call through a wrapper; the
			// worker must hold no shared token. Before ensure-env.sh, which
			// gets one token in its own env only.
			var leaderToken leaderForgeToken
			if runstore.ForgeTokenFromLeader() {
				var err error
				leaderToken, err = useLeaderForgeToken()
				if err != nil {
					err = fmt.Errorf("run-issue: %w", err)
					if wErr := writePreflightFailure(outputPath, stderrPath, err); wErr != nil {
						fmt.Fprintf(os.Stderr, "run-issue: write preflight failure: %v\n", wErr)
					}
					return err
				}
			}
			ensureDevEnv(cmd.Context(), cloneDir, leaderToken.setupEnv())
			if err := workerPreflight(cmd.Context(), cloneDir, preflightCmds); err != nil {
				if wErr := writePreflightFailure(outputPath, stderrPath, err); wErr != nil {
					fmt.Fprintf(os.Stderr, "run-issue: write preflight failure: %v\n", wErr)
				}
				os.Exit(preflightExitCode)
			}
			// Resolve the acpx-config and the prompt file acpx opens with --file.
			// The PV-free worker carries no shared volume, so both arrive from the
			// run store rather than a mounted path (issue #1089).
			var acpxConfig *agent.Config
			// The DB-backed acpx-config fallback needs the config DB on a shared
			// volume, which a PV-free worker does not have: the leader resolves the
			// config and stages it in the store. An explicit --acpx-config path is
			// equally unavailable, so reject it loudly.
			if acpxConfigPath != "" {
				err := fmt.Errorf("run-issue: --acpx-config is not supported; the leader stages the acpx-config in the run store")
				if wErr := writePreflightFailure(outputPath, stderrPath, err); wErr != nil {
					fmt.Fprintf(os.Stderr, "run-issue: write preflight failure: %v\n", wErr)
				}
				return err
			}
			dest, err := os.MkdirTemp("", "run-inputs-")
			if err != nil {
				err = fmt.Errorf("run-issue: create local input dir: %w", err)
				if wErr := writePreflightFailure(outputPath, stderrPath, err); wErr != nil {
					fmt.Fprintf(os.Stderr, "run-issue: write preflight failure: %v\n", wErr)
				}
				return err
			}
			promptPath, acpxConfig, err = fetchRunInputs(store, filepath.Dir(outputPath), dest)
			if err != nil {
				err = fmt.Errorf("run-issue: %w", err)
				if wErr := writePreflightFailure(outputPath, stderrPath, err); wErr != nil {
					fmt.Fprintf(os.Stderr, "run-issue: write preflight failure: %v\n", wErr)
				}
				return err
			}
			// An acpx-config PATH would replace ours and drop the gh wrapper.
			if acpxConfig != nil && runstore.ForgeTokenFromLeader() {
				if err := checkNoForgeTokenEnv(acpxConfig.Env); err != nil {
					err = fmt.Errorf("run-issue: %w", err)
					if wErr := writePreflightFailure(outputPath, stderrPath, err); wErr != nil {
						fmt.Fprintf(os.Stderr, "run-issue: write preflight failure: %v\n", wErr)
					}
					return err
				}
				if p, ok := acpxConfig.Env["PATH"]; ok {
					acpxConfig.Env["PATH"] = leaderToken.agentPath(p)
				}
			}
			spec := agent.StartSpec{
				Config:     acpxConfig,
				CloneDir:   cloneDir,
				Session:    session,
				PromptPath: promptPath,
				OutputPath: outputPath,
				StderrPath: stderrPath,
			}
			// PV-free worker: nothing outlives the Pod except what we push to the
			// RunStore. Restore the environment (acpx session + the agent's
			// working-tree delta) before the run, and snapshot it again at a soft
			// deadline before the wall, so a killed run resumes instead of
			// restarting from zero (issue #1200).
			home := os.Getenv("HOME")
			// With the model proxy (#1585) the agent authenticates with this
			// Pod's token and needs no credential of its own.
			viaProxy, err := useModelProxy(acpxConfig, tokenFile)
			if err != nil {
				err = fmt.Errorf("run-issue: %w", err)
				if wErr := writePreflightFailure(outputPath, stderrPath, err); wErr != nil {
					fmt.Fprintf(os.Stderr, "run-issue: write preflight failure: %v\n", wErr)
				}
				return err
			}
			// Otherwise the Claude OAuth credential is fleet-global shared state
			// that lived on the PVC; pull it so acpx authenticates, and push the
			// CLI-refreshed copy back after the run so the leader stays current.
			if viaProxy {
				fmt.Fprintf(os.Stderr, "run-issue: model requests go through the daemon's model proxy; no agent credential restored\n")
			}
			if !viaProxy {
				if err := restoreCredential(store, home); err != nil {
					err = fmt.Errorf("run-issue: restore credential: %w", err)
					if wErr := writePreflightFailure(outputPath, stderrPath, err); wErr != nil {
						fmt.Fprintf(os.Stderr, "run-issue: write preflight failure: %v\n", wErr)
					}
					return err
				}
			}
			// Key the environment snapshot by the acpx session name, not the
			// per-run dir. A resumed run gets a fresh runDir, so a run-keyed
			// snapshot would never be found — the standing grpc resume bug that
			// left every resume (crash, PR-feedback, CI-fix, timeout) starting
			// with an empty session. sessionName already encodes phase and
			// generation, so a deliberate session reset (the #36 escape hatch)
			// changes the key and starts clean instead of replaying a stale tree.
			keyDir := sessionSnapshotKeyDir(filepath.Dir(outputPath), session)
			sessionsDir := acpxSessionsDir()
			// Gemini keeps its REAL session outside the acpx session store — under
			// $HOME/.gemini/tmp/<project>/chats — and envsnap only snapshots
			// ~/.acpx/sessions. So a resumed PV-free worker restores an acpx record
			// whose gemini-side session is gone; acpx's resume then issues gemini
			// `session/load`, whose resolveSession throws "No previous sessions
			// found for this project", which gemini's ACP layer flattens to
			// "Internal error" — the fault that parked the review lane (#1448, and
			// the opacity #1411 addressed). Gemini resume across workers therefore
			// cannot work with today's snapshot, so start every gemini run from a
			// fresh session: SessionsDir="" makes restoreEnv/saveEnv skip the acpx
			// session tree (the code delta is still restored). Verified on a worker
			// against acpx 0.19.2 + gemini-cli 0.60.0: a fresh gemini ensure+prompt
			// succeeds, while restore-then-resume fails exactly as above. The only
			// thing lost is cross-run gemini conversation continuity, which never
			// worked anyway — the provider store was never in the snapshot.
			//
			// Scope: this keys on the PRIMARY agent. A gemini listed only as a
			// FALLBACK behind another primary still restores a session and could
			// still hit the throw if acpx falls through to it — a narrower,
			// pre-existing case that belongs to per-agent session handling, not
			// here. Keying on "gemini anywhere" would wrongly disable the primary
			// agent's own working session resume whenever gemini is merely a
			// fallback, so primary-only is deliberate.
			if agentIsGemini(spec.Config) {
				sessionsDir = ""
			}
			// The acpx record is only half a Claude session: the conversation
			// itself is claude-agent-acp's <session-id>.jsonl under
			// $HOME/.claude/projects. Snapshot that tree with the acpx store, or a
			// resumed worker's session/resume fails with "Resource not found" and
			// acpx silently opens a fresh session/new (issue C1). Only the
			// project dir of this clone is captured — Claude keys it by cwd, and
			// the clone dir is the stable IssuesDir/<n> — so nothing else under
			// projects/ (e.g. from a pre-C1 leader's credential blob) can ride
			// along or eat the size cap. Follows sessionsDir, so a gemini run
			// (fresh session by design, above) skips it too.
			transcriptsDir := ""
			if sessionsDir != "" {
				transcriptsDir = claudeTranscriptsDir(home, cloneDir)
			}
			if err := restoreEnv(cmd.Context(), store, keyDir, sessionsDir, transcriptsDir, cloneDir); err != nil {
				var conflict *envsnap.ConflictError
				if errors.As(err, &conflict) {
					// The code delta could not be replayed onto the advanced base
					// (same-line drift during a long run against a busy base branch).
					// Restore already rolled the clone back to a clean base and kept
					// the restored session, so resume the conversation on the clean
					// tree rather than discarding the whole run: the agent re-adopts
					// its pushed PR branch and rebuilds the uncommitted tail; its
					// committed work is safe on the remote regardless (issue #1320).
					fmt.Fprintf(os.Stderr, "run-issue: code delta could not be replayed (%v); resuming session-only on a clean base\n", conflict)
				} else {
					// A broken restore (I/O, gzip, missing manifest) leaves the
					// environment unusable; escalate rather than resume blind.
					err = fmt.Errorf("run-issue: restore environment snapshot: %w", err)
					if wErr := writePreflightFailure(outputPath, stderrPath, err); wErr != nil {
						fmt.Fprintf(os.Stderr, "run-issue: write preflight failure: %v\n", wErr)
					}
					os.Exit(preflightExitCode)
				}
			}
			// Save exactly once — primarily after the run below, with the exit
			// path as a backstop. The once-guard stops the backstop from
			// re-packing a post-cancel (or mutated) tree over a good snapshot.
			// context.WithoutCancel keeps the git/pack work alive even when the
			// backstop runs after cmd.Context() was cancelled by a real SIGTERM.
			//
			// The session is always saved (a failed attempt still advances the
			// conversation the next tick resumes). The working-tree delta is saved
			// only when the run was cut short: on a clean success the agent has
			// committed and pushed, so re-capturing the delta would risk a
			// spurious replay conflict on the next same-session resume (e.g. PR
			// feedback) — and a session-only save overwrites any stale delta a
			// prior wind-down left, self-healing the key.
			var saveOnce sync.Once
			doSave := func(includeCode bool) {
				saveOnce.Do(func() {
					if !viaProxy {
						if err := saveCredential(store, home); err != nil {
							fmt.Fprintf(os.Stderr, "run-issue: save credential: %v\n", err)
						}
					}
					codeClone := cloneDir
					if !includeCode {
						codeClone = ""
					}
					if err := saveEnv(context.WithoutCancel(cmd.Context()), store, keyDir, sessionsDir, transcriptsDir, codeClone); err != nil {
						fmt.Fprintf(os.Stderr, "run-issue: save environment snapshot: %v\n", err)
					}
				})
			}
			// Backstop for an abnormal early return (panic): preserve the code too.
			defer doSave(true)
			// Wind-down: cancel acpx at (budget - windDown) so the snapshot runs
			// with the whole terminationGracePeriodSeconds ahead of it, not the
			// ~5s a default-grace SIGKILL would leave after acpx's own 25s.
			runCtx, cancel := context.WithCancel(cmd.Context())
			defer cancel()
			var windDownFired atomic.Bool
			spec.TimedOut = windDownFired.Load
			if budget := workerRunBudget(spec); budget > 0 {
				if soft := budget - config.DefaultWindDown; soft > 0 {
					timer := time.AfterFunc(soft, func() {
						fmt.Fprintf(os.Stderr, "run-issue: wind-down %s before the %s budget: stopping acpx and snapshotting the environment\n", config.DefaultWindDown, budget)
						windDownFired.Store(true)
						cancel()
					})
					defer timer.Stop()
				}
			} else {
				fmt.Fprintf(os.Stderr, "run-issue: no run budget configured; wind-down snapshot disabled (relying on Kubernetes grace)\n")
			}
			runErr := agent.Run(runCtx, spec)
			// A cut-short run (error or wind-down) needs its working-tree delta;
			// a clean success saves the session only.
			doSave(runErr != nil || windDownFired.Load())
			return runErr
		},
	}
	cmd.Flags().StringVar(&acpxConfigPath, "acpx-config", "", "unsupported; the leader stages the acpx-config in the run store (rejected if set)")
	cmd.Flags().IntVar(&issueNumber, "issue", 0, "issue number this worker is running")
	cmd.Flags().StringVar(&session, "session", "", "acpx session name (stable per issue)")
	cmd.Flags().StringVar(&cloneDir, "clone-dir", "", "per-issue clone directory (working directory for acpx)")
	cmd.Flags().StringVar(&promptPath, "prompt", "", "absolute path to the rendered prompt file")
	cmd.Flags().StringVar(&outputPath, "output", "", "where to write the acpx JSON output stream")
	cmd.Flags().StringVar(&stderrPath, "stderr", "", "where to write acpx stderr")
	cmd.Flags().StringVar(&repoURL, "repo-url", "", "forge repo URL the worker clones (required)")
	cmd.Flags().StringVar(&headBranch, "head-branch", "", "branch to check out in the fresh clone (required): the base branch for a new issue, the PR head branch on resume")
	cmd.Flags().StringVar(&credHelper, "git-credential-helper", "", "git credential.helper callback the worker installs for clone/push auth (required)")
	cmd.Flags().StringArrayVar(&preflightCmds, "preflight-cmd", nil, "per-repo capability probe run (via `sh -c`) on the fresh clone before the agent; a non-zero exit fails the worker preflight. Repeatable.")
	return cmd
}

// logPeakRSS prints the container's peak resident memory to stderr, which the
// dispatcher captures into worker-pod.log (and the per-run Web UI surfaces).
// Errors are swallowed to a single note — a diagnostic must never change the
// run's outcome (issue #1175).
func logPeakRSS() {
	bytes, source, err := meminfo.PeakRSSBytes()
	if err != nil {
		fmt.Fprintf(os.Stderr, "run-issue: peak RSS unavailable: %v\n", err)
		return
	}
	fmt.Fprintf(os.Stderr, "run-issue: peak RSS %s (source=%s)\n", meminfo.FormatMiB(bytes), source)
}

// workerPreflight verifies the environment the worker Pod needs before it
// starts the agent. See issue #603: a broken credential helper on the shared
// PVC used to abort the worker during git setup, before acpx ever ran, which
// looked like "empty output.json" and drove the watchdog restart loop.
//
// The checks are cheap and specific — each failure names the exact thing that
// is missing so the escalated issue is diagnosable without kubectl.
// ensureDevEnv runs the repo's scripts/ensure-env.sh in the clone before the
// agent starts, so an agent can reproduce the CI `task check` gate locally
// (issue #1216). It is best-effort and never returns an error: the script is
// itself non-fatal, a repo without it is a no-op, and a flaky install must not
// fail the run — CI is the backstop.
func ensureDevEnv(ctx context.Context, cloneDir string, extraEnv []string) {
	script := filepath.Join(cloneDir, "scripts", "ensure-env.sh")
	if _, err := os.Stat(script); err != nil {
		return // repo without the bootstrap script; nothing to do
	}
	c := exec.CommandContext(ctx, script)
	c.Dir = cloneDir
	c.Env = append(os.Environ(), extraEnv...)
	if out, err := c.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "run-issue: ensure-env.sh failed (continuing; CI is the backstop): %v\n%s\n", err, out)
	}
}

func workerPreflight(ctx context.Context, cloneDir string, preflightCmds []string) error {
	// git is used for every subsequent step (pre-commit install, agent's own
	// commits, push). A missing git binary is the loudest of the failure modes
	// and is checked first.
	if _, err := exec.LookPath("git"); err != nil {
		return fmt.Errorf("worker preflight: git not found on PATH: %w", err)
	}
	if err := exec.CommandContext(ctx, "git", "--version").Run(); err != nil {
		return fmt.Errorf("worker preflight: git --version failed: %w", err)
	}
	// The agent routinely shells out to grep, rg, fd, gh, prek/pre-commit and the
	// other basic tools baked into the worker image. A missing one produces a
	// silent "the agent tried something and it errored" failure that is hard
	// to diagnose from the loop logs — so we assert them up front and name
	// every missing tool in a single message. See issue #705.
	if missing := missingBasicTools(requiredBasicToolsFn()); len(missing) > 0 {
		return fmt.Errorf("worker preflight: basic tools not found on PATH: %s", strings.Join(missing, ", "))
	}
	// The worker's own binary is what the credential helper on the LEADER
	// installed as `credential.helper` for each clone. When the leader and
	// worker share an image (the shipped default) the paths match; when they
	// diverge the mismatch surfaces here rather than silently as a git prompt
	// at push time.
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("worker preflight: resolve own binary path: %w", err)
	}
	if !filepath.IsAbs(exe) {
		return fmt.Errorf("worker preflight: own binary path %q is not absolute", exe)
	}
	// The per-clone credential.helper is a "!<abs-path> git-credential" shell
	// callback. Extract the path and verify it exists and is executable on
	// this Pod. An absent path is the exact incident from issue #597: the
	// helper referenced a bare `auth` name that no longer resolved on the PVC.
	helper, err := readCredentialHelper(ctx, cloneDir)
	if err != nil {
		return fmt.Errorf("worker preflight: read credential.helper for %s: %w", cloneDir, err)
	}
	if helper != "" {
		if err := gitcred.ValidateHelper(helper); err != nil {
			return fmt.Errorf("worker preflight: %w", err)
		}
		binPath := helperBinaryPath(helper)
		if binPath == "" {
			return fmt.Errorf("worker preflight: cannot extract binary path from credential.helper %q", helper)
		}
		info, statErr := os.Stat(binPath)
		if statErr != nil {
			return fmt.Errorf("worker preflight: credential.helper binary %q not found: %w", binPath, statErr)
		}
		if info.Mode()&0o111 == 0 {
			return fmt.Errorf("worker preflight: credential.helper binary %q is not executable (mode %v)", binPath, info.Mode())
		}
	}
	// Per-repo capability probes (Config.PreflightCommands), run last — after
	// the generic tool/helper checks — on the fresh clone. These are the
	// project's own "can this worker validate my code" gate (e.g. that
	// `task analyze` / the build engine is actually reachable), so a missing
	// project toolchain escalates loudly here instead of the agent running
	// blind and burning its retry budget one slow CI round-trip at a time.
	if err := runPreflightCommands(ctx, cloneDir, preflightCmds); err != nil {
		return err
	}
	return nil
}

// preflightCommandTimeout bounds a single capability probe. Probes are meant to
// be cheap "is the toolchain reachable" checks (a --version, a --help), not the
// full validation run, so a probe that hangs past this is itself a broken
// environment and is failed as such. A var (not a const) so tests can shrink it
// without waiting the wall-clock out.
var preflightCommandTimeout = 2 * time.Minute

// runPreflightCommands runs each operator-declared probe via `sh -c` in the
// clone. The first non-zero exit fails the preflight, naming the command and a
// tail of its combined output so the operator sees the real cause (e.g. "dagger:
// sops not found") rather than a downstream symptom. A probe is trusted config
// (config.Repo.Config.PreflightCommands), same trust level as the worker image
// and acpx-config, and runs in the tree the agent would run its tests in — so
// `sh -c` (allowing a pipeline or arguments) adds no trust surface.
func runPreflightCommands(ctx context.Context, cloneDir string, cmds []string) error {
	for _, c := range cmds {
		if strings.TrimSpace(c) == "" {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, preflightCommandTimeout)
		probe := exec.CommandContext(cctx, "sh", "-c", c)
		probe.Dir = cloneDir // run in the repo, where its Taskfile/tooling lives
		// Run the probe in its own process group and, on timeout, SIGKILL the
		// whole group. Otherwise `sh -c` grandchildren (a `sleep`, a backgrounded
		// build) that inherited the output pipe keep it open, and CombinedOutput
		// blocks long past the deadline waiting for EOF — the timeout would not
		// actually bound wall-clock. WaitDelay is a backstop: if a process still
		// lingers after the group kill, force-close the pipes so Wait returns.
		probe.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		probe.Cancel = func() error {
			if probe.Process == nil {
				return nil
			}
			return syscall.Kill(-probe.Process.Pid, syscall.SIGKILL)
		}
		probe.WaitDelay = 5 * time.Second
		out, err := probe.CombinedOutput()
		timedOut := cctx.Err() == context.DeadlineExceeded
		cancel()
		if timedOut {
			// A SIGKILLed probe returns "signal: killed", which hides the real
			// cause; name the cap so the operator knows to speed the probe up or
			// fix the environment it is waiting on.
			return &capabilityProbeError{fmt.Sprintf("worker preflight: capability probe %q timed out after %s\n%s",
				c, preflightCommandTimeout, strings.TrimSpace(tailString(string(out), 2000)))}
		}
		if err != nil {
			return &capabilityProbeError{fmt.Sprintf("worker preflight: capability probe %q failed: %v\n%s",
				c, err, strings.TrimSpace(tailString(string(out), 2000)))}
		}
	}
	return nil
}

// tailString returns roughly the last n bytes of s (whole string when shorter),
// so a probe's failure message quotes the end of its output — where the actual
// error usually is — without flooding the escalation comment. It advances to the
// next UTF-8 rune boundary so the tail never begins mid-sequence (which would
// render as U+FFFD in the escalation text).
func tailString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	t := s[len(s)-n:]
	for len(t) > 0 && !utf8.RuneStart(t[0]) {
		t = t[1:]
	}
	return t
}

// missingBasicTools returns the subset of tools that are not resolvable as
// executable regular files on PATH. Order preserved so the error message
// reports names in the operator-supplied order.
//
// A tool entry may name "|"-joined alternatives (e.g. "prek|pre-commit"): it
// counts as present when any one alternative resolves, and is reported missing
// under its pipe-joined name only when none do. This mirrors the doctor's
// bin.tools check (see doctor.checkToolBins) so the two enforce one contract.
func missingBasicTools(tools []string) []string {
	var missing []string
	for _, entry := range tools {
		if !anyToolResolves(entry) {
			missing = append(missing, entry)
		}
	}
	return missing
}

// anyToolResolves reports whether any "|"-joined alternative in entry resolves
// as an executable regular file on PATH.
func anyToolResolves(entry string) bool {
	for _, name := range strings.Split(entry, "|") {
		path, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return true
		}
	}
	return false
}

// readCredentialHelper returns the value git-config reports for
// credential.helper in dir, or "" if no local value is set. A tests-friendly
// missing-key exit (5) is silently mapped to "".
func readCredentialHelper(ctx context.Context, dir string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "config", "--local", "--get", "credential.helper")
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		// `git config --get` exits 1 when the key is absent; that is not
		// an error for our purposes — a clone without a helper is fine.
		if errors.As(err, &ee) && ee.ExitCode() == 1 {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// helperBinaryPath extracts the absolute path of the binary the shell-callback
// credential.helper invokes. Mirrors ValidateHelper's parse. Empty result means
// the callback shape is not one this preflight can inspect.
func helperBinaryPath(helper string) string {
	rest, ok := strings.CutPrefix(helper, "!")
	if !ok {
		return ""
	}
	rest = strings.TrimLeft(rest, " \t")
	if q, ok := strings.CutPrefix(rest, "'"); ok {
		if end := strings.IndexByte(q, '\''); end >= 0 {
			return q[:end]
		}
		return ""
	}
	if i := strings.IndexAny(rest, " \t"); i >= 0 {
		return rest[:i]
	}
	return rest
}

// writePreflightFailure writes a JSON-RPC error line to outputPath (matching
// the shape ParseResult reads from real acpx output) plus a plain-text one-liner
// to stderrPath. The error.data.errorKind is preflightErrorKind so #602 can
// render "worker environment broken" distinct from "agent errored" — or
// capabilityProbeErrorKind when one of the repo's own probes failed (#1481).
func writePreflightFailure(outputPath, stderrPath string, cause error) error {
	kind := preflightErrorKind
	var probeErr *capabilityProbeError
	if errors.As(cause, &probeErr) {
		kind = capabilityProbeErrorKind
	}
	// stderrPath shares the run directory with outputPath; the store writes both
	// under runDir. Routed through the seam so a grpc worker's preflight failure
	// still reaches the leader (issue #1089).
	return agent.WritePreflightFailure(filepath.Dir(outputPath), kind, cause)
}

// prepareWorkerClone materialises a PV-free (grpc-backend) worker's clone the
// way the leader used to before dispatch, but from the forge instead of a
// shared-volume cache: it clones headBranch fresh (clone.Ensure authenticates
// via the credential helper), installs that helper into the clone so the agent's
// push authenticates, and activates pre-commit hooks if the repo ships a config.
// Because every run clones fresh, the checkout is already at the branch's forge
// tip — the leader's stale-clone syncBranch step is unnecessary here.
func prepareWorkerClone(ctx context.Context, repoURL, headBranch, cloneDir, helper string) error {
	if err := clone.Ensure(ctx, repoURL, headBranch, cloneDir, helper); err != nil {
		return fmt.Errorf("clone %s (%s): %w", repoURL, headBranch, err)
	}
	if err := gitcred.Install(ctx, cloneDir, helper); err != nil {
		return fmt.Errorf("install credential helper: %w", err)
	}
	if err := clone.ActivatePreCommit(ctx, cloneDir); err != nil {
		return fmt.Errorf("activate pre-commit: %w", err)
	}
	return nil
}

// restoreCredential pulls the leader's fleet-global agent credential into the
// worker's $HOME so acpx can authenticate. It is a no-op for the fs backend
// (which does not implement CredentialSyncer — the credential is already on the
// shared volume) so callers need not branch on the backend.
func restoreCredential(store runstore.RunStore, home string) error {
	cs, ok := store.(runstore.CredentialSyncer)
	if !ok {
		return nil
	}
	rc, err := cs.GetCredential()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	return sessionsnap.Unpack(rc, home)
}

// saveCredential pushes the worker's (CLI-refreshed) agent credential back to
// the leader so its durable copy stays current. No-op for the fs backend. It
// skips the push when the run never established a credential (no agent marker
// file present), so a failed auth cannot clobber the leader's good copy with an
// empty one.
func saveCredential(store runstore.RunStore, home string) error {
	cs, ok := store.(runstore.CredentialSyncer)
	if !ok {
		return nil
	}
	// Skip only when NO agent credential exists at all. Since the worker pulled
	// the leader's blob at restore, some marker is usually present even for a
	// claude-only run; that is fine because the push is an overlay (the
	// leader installs only the files present and never deletes), so a blob
	// that happens to omit an agent cannot wipe the leader's copy of it.
	if !runstore.HasCredential(home) {
		return nil
	}
	pr, pw := io.Pipe()
	go func() {
		// Only the refreshable marker files: the leader drops anything else
		// (issue #1542), so packing more would only ship data it discards.
		pw.CloseWithError(sessionsnap.PackEntries(home, runstore.CredentialPushEntries, pw))
	}()
	return cs.PutCredential(pr)
}

// acpxSessionsDir is the acpx session store the worker snapshots in grpc mode.
// acpx creates it under the worker's per-Pod emptyDir $HOME; it is captured to /
// restored from the leader's RunStore between runs (no mounted volume — see
// restoreEnv/saveEnv).
func acpxSessionsDir() string {
	return filepath.Join(os.Getenv("HOME"), ".acpx", "sessions")
}

// claudeTranscriptsDir is Claude's conversation store for cwd under home:
// $HOME/.claude/projects/<cwd with every non-alphanumeric byte replaced by
// "-">, the layout Claude Code uses (/data/agentloop/r/issues/7 →
// -data-agentloop-r-issues-7). Snapshotted with the acpx session tree (see
// envsnap.PackOptions.TranscriptsDir).
func claudeTranscriptsDir(home, cwd string) string {
	key := []byte(cwd)
	for i, c := range key {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			key[i] = '-'
		}
	}
	return filepath.Join(home, ".claude", "projects", string(key))
}

// agentIsGemini reports whether the run's PRIMARY acpx agent is gemini. The
// primary is Agents[0] when the fallback list is set (acpx tries it first),
// else the single Agent. Gemini is the one agent whose session cannot survive
// the envsnap round-trip (its session store lives outside ~/.acpx/sessions), so
// the restore site uses this to start gemini runs from a fresh session.
func agentIsGemini(cfg *agent.Config) bool {
	if cfg == nil {
		return false
	}
	if len(cfg.Agents) > 0 {
		return cfg.Agents[0] == "gemini"
	}
	return cfg.Agent == "gemini"
}

// sessionSnapshotKeyDir is runstore.SessionSnapshotKeyDir, kept under its
// old name for the worker's callers.
func sessionSnapshotKeyDir(runDir, session string) string {
	return runstore.SessionSnapshotKeyDir(runDir, session)
}

// workerRunBudget is the worker's run budget as a duration: the prompt override
// (spec.TimeoutSecs) when set, else the loop-wide acpx-config timeout. Zero when
// neither is configured, which disables the wind-down snapshot.
func workerRunBudget(spec agent.StartSpec) time.Duration {
	secs := spec.TimeoutSecs
	if secs <= 0 && spec.Config != nil {
		secs = spec.Config.Timeout
	}
	if secs <= 0 {
		return 0
	}
	return time.Duration(secs) * time.Second
}

// restoreEnv restores a resumed run's environment snapshot — the acpx session
// tree into sessionsDir and the agent's working-tree delta onto the fresh clone
// — keyed by the acpx session name. A first run for the session has no snapshot
// yet, which is not an error. A code replay conflict is surfaced (as
// *envsnap.ConflictError) with the clone already rolled back to a clean base, so
// the caller resumes session-only rather than discarding the whole run.
func restoreEnv(ctx context.Context, store runstore.RunStore, keyDir, sessionsDir, transcriptsDir, cloneDir string) error {
	rc, err := store.GetSessionSnapshot(keyDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	res, err := envsnap.Unpack(ctx, rc, envsnap.UnpackOptions{SessionsDir: sessionsDir, TranscriptsDir: transcriptsDir, CloneDir: cloneDir})
	// Logged even alongside a ConflictError: the session tree was restored
	// (minus these) before the code replay failed.
	if len(res.DroppedLocks) > 0 {
		fmt.Fprintf(os.Stderr, "run-issue: env snapshot restore dropped %d stale acpx lock file(s) a previous worker left in the session store (issue #1494): %s\n", len(res.DroppedLocks), strings.Join(res.DroppedLocks, ", "))
	}
	return err
}

// saveEnv packs the environment (acpx session tree + working-tree delta) and
// stores it keyed by the acpx session name so the next run resumes it. The
// tar.gz is streamed through an io.Pipe so it never fully buffers in memory. A
// dropped oversized code delta is logged — no silent truncation.
func saveEnv(ctx context.Context, store runstore.RunStore, keyDir, sessionsDir, transcriptsDir, cloneDir string) error {
	pr, pw := io.Pipe()
	go func() {
		res, err := envsnap.Pack(ctx, pw, envsnap.PackOptions{SessionsDir: sessionsDir, TranscriptsDir: transcriptsDir, CloneDir: cloneDir})
		if err == nil {
			if res.TranscriptsSkipped {
				fmt.Fprintf(os.Stderr, "run-issue: env snapshot dropped agent transcripts: %s (the next resume starts a fresh conversation)\n", res.TranscriptsSkipReason)
			} else if transcriptsDir != "" {
				fmt.Fprintf(os.Stderr, "run-issue: env snapshot captured %d bytes of agent transcripts\n", res.TranscriptBytes)
			}
			if len(res.DroppedLocks) > 0 {
				fmt.Fprintf(os.Stderr, "run-issue: env snapshot left out %d acpx lock file(s) still held at save time (issue #1494): %s\n", len(res.DroppedLocks), strings.Join(res.DroppedLocks, ", "))
			}
			switch {
			case res.CodeSkipped:
				fmt.Fprintf(os.Stderr, "run-issue: env snapshot dropped code delta: %s (session still captured)\n", res.CodeSkipReason)
			case res.HasCode:
				fmt.Fprintf(os.Stderr, "run-issue: env snapshot captured %d bytes of code delta\n", res.CodeBytes)
			}
		}
		pw.CloseWithError(err)
	}()
	return store.PutSessionSnapshot(keyDir, pr)
}

// fetchRunInputs materialises the leader-staged run inputs for a PV-free
// (grpc-backend) worker: it pulls the prompt and acpx-config from the run store
// and lands the prompt as a local file acpx can open with --file. In fs mode
// these already live on the shared volume and this is never called. runDir is
// the logical run directory (…/<loop>/issues/<n>/run-<ts>) both leader and
// worker key on; dest is a worker-local scratch dir (an emptyDir in the Pod).
func fetchRunInputs(store runstore.RunStore, runDir, dest string) (string, *agent.Config, error) {
	prompt, err := store.GetPrompt(runDir)
	if err != nil {
		return "", nil, fmt.Errorf("fetch prompt from run store: %w", err)
	}
	promptPath := filepath.Join(dest, "prompt.md")
	if err := os.WriteFile(promptPath, prompt, 0o600); err != nil {
		return "", nil, fmt.Errorf("write local prompt: %w", err)
	}
	cfgBytes, err := store.GetConfig(runDir)
	if err != nil {
		return "", nil, fmt.Errorf("fetch acpx-config from run store: %w", err)
	}
	cfg, err := agent.ParseConfig(cfgBytes)
	if err != nil {
		return "", nil, fmt.Errorf("parse acpx-config from run store: %w", err)
	}
	return promptPath, cfg, nil
}
