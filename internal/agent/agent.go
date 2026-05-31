// Package agent runs an agent for one issue via the acpx CLI.
//
// acpx is started detached (its own session, like nohup) so it keeps running
// after the short-lived cron process exits. Its JSON output is captured to
// run-XXXX/output.json; a later cron tick detects completion when the per-issue
// lock goes stale and then parses that file (README "Loop", for-each-2).
package agent

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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

// Config is the per-repo acpx-config file: which agent to run and extra flags.
//
// acpx is invoked as:
//
//	acpx [GlobalArgs] --format json <Agent> exec [ExecArgs] --file <prompt>
//
// GlobalArgs are acpx-global flags (before the agent), e.g. --json-strict,
// --policy, --no-terminal, --suppress-reads. ExecArgs are exec-scoped prompt
// options (after "exec").
type Config struct {
	// Agent is the acpx agent name, e.g. "claude", "codex", "gemini".
	Agent string `yaml:"agent"`

	// GlobalArgs are acpx-global flags placed before the agent name.
	GlobalArgs []string `yaml:"globalArgs"`

	// ExecArgs are exec-scoped flags placed after the "exec" subcommand.
	ExecArgs []string `yaml:"execArgs"`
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

	// PromptPath is the rendered prompt file passed to acpx via --file.
	PromptPath string

	// OutputPath and StderrPath receive the agent's stdout and stderr.
	OutputPath string
	StderrPath string
}

// args builds the acpx argument vector:
//
//	[GlobalArgs] --format json <Agent> exec [ExecArgs] --file <prompt>
func (s StartSpec) args() []string {
	var args []string
	args = append(args, s.Config.GlobalArgs...)
	args = append(args, "--format", OutputFormat)
	args = append(args, s.Config.Agent, "exec")
	args = append(args, s.Config.ExecArgs...)
	args = append(args, "--file", s.PromptPath)
	return args
}

// Start launches acpx detached and returns its PID. It does not wait for the
// process: the caller records the PID in the per-issue lock and lets a later
// cron tick detect completion.
func Start(spec StartSpec) (int, error) {
	if spec.Config == nil {
		return 0, fmt.Errorf("agent: nil config")
	}
	bin := spec.Bin
	if bin == "" {
		bin = ExeName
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

	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start %s: %w", bin, err)
	}
	pid := cmd.Process.Pid
	// Release our handle so the kernel reparents the child to init on exit;
	// we never Wait (we are about to exit too).
	_ = cmd.Process.Release()
	return pid, nil
}

// WritePrompt writes content to runDir/PromptFile and returns its path.
func WritePrompt(runDir, content string) (string, error) {
	path := filepath.Join(runDir, PromptFile)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return "", err
	}
	return path, nil
}
