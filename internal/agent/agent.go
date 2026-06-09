// Package agent runs an agent for one issue via the acpx CLI.
//
// acpx is started detached (its own session, like nohup) so it keeps running
// after the short-lived cron process exits. Its JSON output is captured to
// run-XXXX/output.json; a later cron tick detects completion when the per-issue
// lock goes stale and then parses that file (README "Loop", for-each-2).
//
// Runs use acpx's persistent-session form (`<agent> -s <name>`), not the
// one-shot `exec` form, so that a process that crashes mid-run can be relaunched
// against the same session in a later tick. acpx itself transparently respawns
// the agent and reconnects via session/resume or session/load (see README
// "Locking and crash recovery").
package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"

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
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if c.Agent == "" {
		return nil, fmt.Errorf("invalid %s: agent is required", path)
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
}

// args builds the acpx argument vector:
//
//	[GlobalArgs] --timeout <n> --format json <Agent> [PromptArgs] -s <Session> --file <prompt>
func (s StartSpec) args() []string {
	var args []string
	args = append(args, s.Config.GlobalArgs...)
	if s.Config.Timeout > 0 {
		args = append(args, "--timeout", strconv.Itoa(s.Config.Timeout))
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

// Run executes one acpx invocation in the foreground and blocks until it
// finishes. It is the launch path used by the per-issue worker Pod under
// Kubernetes (the worker process IS the agent's parent and exits when acpx
// exits), as opposed to Start, which detaches acpx into its own session for
// the local cron-tick model.
//
// The session-ensure step and stream wiring match Start so output.json is
// produced the same way regardless of which dispatch mode launched the agent.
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
	if err := ensureSession(bin, spec); err != nil {
		return err
	}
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
	cmd := exec.CommandContext(ctx, bin, spec.args()...)
	cmd.Dir = spec.CloneDir
	cmd.Stdin = stdin
	cmd.Stdout = out
	cmd.Stderr = errf
	// No Setsid: the worker Pod's lifecycle is the agent's lifecycle, so the
	// child should die with us on Pod shutdown rather than be reparented.
	return cmd.Run()
}

// Start launches acpx detached and returns its PID. It does not wait for the
// process: the caller records the PID in the per-issue lock and lets a later
// cron tick detect completion.
//
// Before launching the prompt, Start runs `acpx <Agent> sessions ensure` in the
// same cwd so the session record exists when the prompt is dispatched. The
// ensure call is synchronous; a failure aborts the launch.
func Start(spec StartSpec) (int, error) {
	if spec.Config == nil {
		return 0, fmt.Errorf("agent: nil config")
	}
	if spec.Session == "" {
		return 0, fmt.Errorf("agent: empty session name")
	}
	bin := spec.Bin
	if bin == "" {
		bin = ExeName
	}

	// Run workspace setup script if present
	setupScript := "agentloop-setup.bash"
	if _, err := os.Stat(filepath.Join(spec.CloneDir, setupScript)); err == nil {
		cmd := exec.Command("bash", "./"+setupScript)
		cmd.Dir = spec.CloneDir
		if out, err := cmd.CombinedOutput(); err != nil {
			return 0, fmt.Errorf("workspace setup failed: %w: %s", err, out)
		}
	}

	if err := ensureSession(bin, spec); err != nil {
		return 0, err
	}

	stdin, err := os.Open(os.DevNull)
	if err != nil {
		return 0, err
	}
	defer func() { _ = stdin.Close() }()

	out, err := os.Create(spec.OutputPath)
	if err != nil {
		return 0, err
	}
	defer func() { _ = out.Close() }()

	errf, err := os.Create(spec.StderrPath)
	if err != nil {
		return 0, err
	}
	defer func() { _ = errf.Close() }()

	cmd := exec.Command(bin, spec.args()...)
	cmd.Dir = spec.CloneDir
	cmd.Stdin = stdin
	cmd.Stdout = out
	cmd.Stderr = errf
	// Setsid detaches the child into its own session so it survives the parent
	// (the cron process) exiting.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	sealInheritedFDs()
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start %s: %w", bin, err)
	}
	pid := cmd.Process.Pid
	// Release our handle so the kernel reparents the child to init on exit;
	// we never Wait (we are about to exit too).
	_ = cmd.Process.Release()
	return pid, nil
}

// ensureSession runs `acpx <Agent> sessions ensure --name <Session>`
// synchronously in spec.CloneDir. ensure is idempotent (a no-op when the
// session already exists), so the only thing that matters is the exit code.
func ensureSession(bin string, spec StartSpec) error {
	cmd := exec.Command(bin, spec.ensureSessionArgs()...)
	cmd.Dir = spec.CloneDir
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
// with --acpx-config. The worker does not have the loop config tree mounted, so
// it cannot re-derive the acpx-config path from --loop the way the local
// (in-leader) dispatch can.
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

// sealInheritedFDs marks all open file descriptors ≥ 3 (non-stdio) as
// close-on-exec. This prevents the detached acpx child from inheriting lock
// descriptors or other fds that leaked into this process from its parent (e.g.
// a flock fd opened by a cron wrapper script).
func sealInheritedFDs() {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return
	}
	for _, e := range entries {
		n, err := strconv.Atoi(e.Name())
		if err != nil || n < 3 {
			continue
		}
		syscall.CloseOnExec(n)
	}
}
