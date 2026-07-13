// Package agent runs an agent for one issue via the acpx CLI.
//
// acpx is invoked synchronously by the per-issue worker Pod: the worker
// process is acpx's parent and exits when acpx exits, so the Kubernetes Job's
// status is the lock's liveness signal.
//
// Runs use acpx's persistent-session form (`<agent> -s <name>`), not the
// one-shot `exec` form, so that a process that crashes mid-run can be
// relaunched against the same session in a later tick. acpx itself
// transparently respawns the agent and reconnects via session/resume or
// session/load.
//
// Shutdown contract: when the parent context is cancelled (e.g. the worker
// Pod receives SIGTERM after Kubernetes' activeDeadlineSeconds elapses, see
// main.go's signal.NotifyContext), child processes are forwarded SIGTERM
// rather than the os/exec default of SIGKILL, and given shutdownGrace to flush
// state and exit before Go escalates to SIGKILL. This lets acpx persist its
// session record so the next tick's resume picks up where the killed run left
// off (issue #340, see also #298 for the mid-flight timeout retry path).
package agent

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
)

// File names written inside a run directory (NNNN.meta/run-XXXX/).
const (
	PromptFile = "prompt.md"
	OutputFile = "output.json"
	StderrFile = "stderr"

	// ExeName is the executable base name recorded in the per-issue lock.
	ExeName = "acpx"

	// OutputFormat is passed to acpx so output is machine-readable.
	OutputFormat = "json"
)

// defaultTimeout is the maximum seconds an acpx session may run. Operators can
// override it with a timeout field in their acpx-config.
const defaultTimeout = 1800

// shutdownGrace bounds how long a child process has to handle SIGTERM and exit
// cleanly after the parent context is cancelled, before Go escalates to
// SIGKILL via Cmd.WaitDelay. Must stay comfortably under the worker Pod's
// terminationGracePeriodSeconds (Kubernetes default: 30s) so the grace window
// belongs to us and not to the kubelet. Override with SetShutdownGrace from
// tests that need a faster escalation.
var shutdownGrace = 25 * time.Second

// SetShutdownGrace overrides the SIGTERM→SIGKILL grace window for the calling
// test and restores the previous value on t.Cleanup. The Cleanup-only
// interface keeps it impossible to call from production code, which never has
// a *testing.T to hand in.
func SetShutdownGrace(t interface{ Cleanup(func()) }, d time.Duration) {
	prev := shutdownGrace
	shutdownGrace = d
	t.Cleanup(func() { shutdownGrace = prev })
}

// Config is the per-repo acpx-config file: which agent to run and extra flags.
//
// acpx is invoked as:
//
//	acpx [GlobalArgs] --timeout <n> --format json <Agent> [PromptArgs] -s <Session> --file <prompt>
//
// GlobalArgs are acpx-global flags placed before the agent name, e.g.
// --json-strict, --policy, --no-terminal, --suppress-reads. PromptArgs are
// agent-scoped flags placed after the agent name, e.g. --model. The
// persistent-session form is used (no `exec` subcommand) so a crashed agent
// process can be relaunched against the same session in a later tick (see
// package doc).
type Config struct {
	// Agent is the acpx agent name, e.g. "claude", "codex", "gemini".
	Agent string `yaml:"agent"`

	// Agents is the list of agents to try in order (configurable fallback).
	// If empty, defaults to [Agent] or fallback sequence.
	Agents []string `yaml:"agents"`

	// GlobalArgs are acpx-global flags placed before the agent name.
	GlobalArgs []string `yaml:"globalArgs"`

	// PromptArgs are agent-scoped flags placed after the agent name. Examples:
	// --model, --max-turns, --append-system-prompt.
	PromptArgs []string `yaml:"promptArgs"`

	// Account is a free-text label (e.g. "personal", "work@acme") that
	// disambiguates which agent login agentloop is invoking. Agent CLIs do not
	// expose the signed-in account, so this label is the operator's only way to
	// tell two accounts apart at a glance. agentloop appends it to every output
	// it writes back to an issue (see internal/loop.postResult). Empty by
	// default; no validation.
	Account string `yaml:"account"`

	// Timeout is the maximum number of seconds an acpx session may run before
	// it is killed. Defaults to defaultTimeout when zero or unset.
	// Set to -1 to disable the timeout entirely.
	Timeout int `yaml:"timeout"`
}

// LoadConfig reads and validates the acpx-config file. Parsing is strict:
// unknown fields are an error.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c, err := ParseConfig(data)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return c, nil
}

// ParseConfig decodes the acpx-config YAML text and applies the same defaults
// LoadConfig would. Used by the daemon to rehydrate the config from a text
// column in the config DB (issue #687) without a temporary file.
func ParseConfig(data []byte) (*Config, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, err
	}
	if len(c.Agents) == 0 {
		if c.Agent == "" {
			c.Agents = []string{"claude"}
		} else {
			c.Agents = []string{c.Agent}
		}
	}
	if c.Agent == "" {
		c.Agent = c.Agents[0]
	}
	if c.Timeout == 0 {
		c.Timeout = defaultTimeout
	}
	return &c, nil
}

// Issue is the issue context passed to the agent in addition to the prompt.
type Issue struct {
	Number int
	Title  string
	URL    string
	Body   string
}

// RenderPrompt combines the prompt instructions with the issue context.
func RenderPrompt(instructions string, issue Issue) string {
	return fmt.Sprintf("%s\n\n---\n\n# Issue #%d: %s\n\nURL: %s\n\n%s\n",
		instructions, issue.Number, issue.Title, issue.URL, issue.Body)
}

// StartSpec describes one agent launch.
type StartSpec struct {
	// Bin is the acpx executable. Defaults to ExeName when empty.
	Bin string

	Config *Config

	// CloneDir is the working directory for the agent (the issue's clone).
	CloneDir string

	// Session is the acpx session name (passed via -s). Stable per issue so
	// that a relaunch after a crash resumes the same conversation.
	Session string

	// PromptPath is the rendered prompt file passed to acpx via --file.
	PromptPath string

	// OutputPath and StderrPath receive the agent's stdout and stderr.
	OutputPath string
	StderrPath string

	// TimeoutSecs is the per-prompt run budget in seconds. When non-zero it
	// overrides Config.Timeout for both the acpx --timeout flag and the
	// dispatcher's Job activeDeadlineSeconds, so a long-running prompt can
	// raise its budget without also raising the loop-wide acpx-config
	// default. Zero falls back to Config.Timeout.
	TimeoutSecs int
}

// effectiveTimeoutSecs returns the per-run timeout in seconds: the prompt
// override (TimeoutSecs) when set, otherwise the loop-wide Config.Timeout.
func (s StartSpec) effectiveTimeoutSecs() int {
	if s.TimeoutSecs > 0 {
		return s.TimeoutSecs
	}
	return s.Config.Timeout
}

// args builds the acpx argument vector:
//
//	[GlobalArgs] --timeout <n> --format json <Agent> [PromptArgs] -s <Session> --file <prompt>
func (s StartSpec) args() []string {
	var args []string
	args = append(args, s.Config.GlobalArgs...)
	if t := s.effectiveTimeoutSecs(); t > 0 {
		args = append(args, "--timeout", strconv.Itoa(t))
	}
	args = append(args, "--format", OutputFormat)
	args = append(args, s.Config.Agent)
	args = append(args, s.Config.PromptArgs...)
	args = append(args, "-s", s.Session, "--file", s.PromptPath)
	return args
}

// ensureSessionArgs builds the acpx argv that creates (or no-ops) the named
// session synchronously before a prompt is dispatched:
//
//	[GlobalArgs] <Agent> sessions ensure --name <Session>
//
// acpx's prompt form requires the session to already exist; running ensure
// first turns a missing session into a no-op rather than a launch failure.
func (s StartSpec) ensureSessionArgs() []string {
	var args []string
	args = append(args, s.Config.GlobalArgs...)
	args = append(args, s.Config.Agent, "sessions", "ensure", "--name", s.Session)
	return args
}

// workspaceSetupScript is the optional per-clone bootstrap script the worker
// runs immediately before invoking acpx. It lets repositories install
// dependencies or stage tools the agent needs without baking them into the
// worker image.
const workspaceSetupScript = "agentloop-setup.bash"

// Run executes one acpx invocation in the foreground and blocks until it
// finishes. It is the launch path used by the per-issue worker Pod under
// Kubernetes (the worker process IS the agent's parent and exits when acpx
// exits), so the Job's status is the lock's liveness signal.
//
// Before launching the prompt, Run executes the workspace setup script (if
// present) and then `acpx <Agent> sessions ensure` in spec.CloneDir so the
// session record exists when the prompt is dispatched. Both pre-steps are
// synchronous; a failure aborts the launch.
func Run(ctx context.Context, spec StartSpec) error {
	if spec.Config == nil {
		return fmt.Errorf("agent: nil config")
	}
	if spec.Session == "" {
		return fmt.Errorf("agent: empty session name")
	}
	bin := spec.Bin
	if bin == "" {
		bin = ExeName
	}
	if err := runWorkspaceSetup(ctx, spec.CloneDir); err != nil {
		return err
	}

	// Prove acpx can prepare its queue directory before handing it the run. Its
	// queue owner is spawned with stdio:"ignore", so when it dies on a bad
	// queue dir acpx reports only a timeout — "Session queue owner failed to
	// start" — with no exit code and no output, and the run is unexplainable
	// (issue #815). Fail here instead, saying exactly what is wrong.
	if err := preflightQueueDir(os.Getenv("HOME")); err != nil {
		return err
	}

	// Drop queue-owner locks no live owner could be serving before acpx reads
	// them. In the k8s dispatcher every worker Pod shares $HOME on a PV while
	// the pids and sockets those locks name are pod-local, so acpx's liveness
	// check reads a previous pod's lock as a live owner in this one — and
	// either fails the run with "Session queue owner failed to start" or
	// SIGKILLs the innocent process now holding that pid (issue #811).
	if n := pruneStaleQueueLocks(os.Getenv("HOME"), time.Now()); n > 0 {
		slog.InfoContext(ctx, "pruned unreachable acpx queue locks before run", "component", "agent", "count", n)
	}

	agents := spec.Config.Agents
	if len(agents) == 0 {
		agents = []string{spec.Config.Agent}
	}

	var lastErr error
	var succeededAgent string

	for i, ag := range agents {
		if err := ctx.Err(); err != nil {
			return err
		}

		cfgCopy := *spec.Config
		cfgCopy.Agent = ag

		runSpec := spec
		runSpec.Config = &cfgCopy

		if len(agents) > 1 {
			slog.InfoContext(ctx, "trying agent", "agent", ag, "attempt", i+1, "total", len(agents))
		}

		if err := ensureSession(ctx, bin, runSpec); err != nil {
			lastErr = fmt.Errorf("agent %q: ensureSession failed: %w", ag, err)
			slog.ErrorContext(ctx, "agent failed to ensure session", "agent", ag, "err", err)
			break
		}

		runErr := func() error {
			stdin, err := os.Open(os.DevNull)
			if err != nil {
				return err
			}
			defer func() { _ = stdin.Close() }()

			out, err := os.Create(spec.OutputPath)
			if err != nil {
				return err
			}
			defer func() { _ = out.Close() }()

			errf, err := os.Create(spec.StderrPath)
			if err != nil {
				return err
			}
			defer func() { _ = errf.Close() }()

			cmd := exec.CommandContext(ctx, bin, runSpec.args()...)
			cmd.Dir = spec.CloneDir
			cmd.Stdin = stdin
			cmd.Stdout = out
			cmd.Stderr = errf
			setGracefulCancel(cmd)
			return cmd.Run()
		}()

		res := Result{}
		if outBytes, readErr := os.ReadFile(spec.OutputPath); readErr == nil {
			res = ParseResult(outBytes)
		}

		if runErr != nil || !res.Success {
			lastErr = runErr
			if lastErr == nil && res.ErrorMessage != "" {
				lastErr = fmt.Errorf("%s", res.ErrorMessage)
			}

			if i < len(agents)-1 && IsRateLimit(res) {
				slog.WarnContext(ctx, "agent hit a rate/quota limit, falling back to the next agent", "agent", ag, "err", lastErr)
				continue
			}
			break
		}

		succeededAgent = ag
		lastErr = nil
		break
	}

	finalAgent := succeededAgent
	if finalAgent == "" && len(agents) > 0 {
		finalAgent = agents[len(agents)-1]
	}
	if finalAgent != "" {
		spec.Config.Agent = finalAgent
		runDir := filepath.Dir(spec.OutputPath)
		if _, err := WriteConfig(runDir, spec.Config); err != nil {
			slog.ErrorContext(ctx, "failed to write final acpx-config", "err", err)
		}
	}

	return lastErr
}

// setGracefulCancel wires Cmd.Cancel + Cmd.WaitDelay so a parent context
// cancellation forwards SIGTERM to the child (instead of os/exec's default
// SIGKILL) and only escalates to SIGKILL once shutdownGrace has elapsed
// without the child exiting. This is what makes a Kubernetes-driven
// activeDeadlineSeconds SIGTERM reach acpx as SIGTERM, so the session is
// flushed cleanly before the worker Pod dies (issue #340).
func setGracefulCancel(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = shutdownGrace
}

// runWorkspaceSetup runs ./agentloop-setup.bash in cloneDir if present. It is
// a no-op when the script is missing.
func runWorkspaceSetup(ctx context.Context, cloneDir string) error {
	if _, err := os.Stat(filepath.Join(cloneDir, workspaceSetupScript)); err != nil {
		return nil
	}
	cmd := exec.CommandContext(ctx, "bash", "./"+workspaceSetupScript)
	cmd.Dir = cloneDir
	setGracefulCancel(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("workspace setup failed: %w: %s", err, out)
	}
	return nil
}

// ensureSession runs `acpx <Agent> sessions ensure --name <Session>`
// synchronously in spec.CloneDir. ensure is idempotent (a no-op when the
// session already exists), so the only thing that matters is the exit code.
func ensureSession(ctx context.Context, bin string, spec StartSpec) error {
	cmd := exec.CommandContext(ctx, bin, spec.ensureSessionArgs()...)
	cmd.Dir = spec.CloneDir
	setGracefulCancel(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("acpx sessions ensure %q: %w: %s", spec.Session, err, out)
	}
	return nil
}

// WritePrompt writes content to runDir/PromptFile and returns its path.
func WritePrompt(runDir, content string) (string, error) {
	path := filepath.Join(runDir, PromptFile)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// AcpxConfigFile is the acpx-config filename staged in a run directory for the
// Kubernetes worker Pod to load via --acpx-config.
const AcpxConfigFile = "acpx-config"

// WriteConfig marshals c to runDir/AcpxConfigFile and returns its path.
//
// The Kubernetes JobDispatcher stages the loop's acpx-config next to the
// rendered prompt on the shared volume so the worker Pod can load it directly
// with --acpx-config. Since issue #687 the loop/ file tree is gone and the
// v2 config DB is the sole source of truth; --acpx-config is the only path
// the worker uses to load its acpx-config.
func WriteConfig(runDir string, c *Config) (string, error) {
	data, err := yaml.Marshal(c)
	if err != nil {
		return "", err
	}
	path := filepath.Join(runDir, AcpxConfigFile)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", err
	}
	return path, nil
}
