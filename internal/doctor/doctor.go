// Package doctor validates the worker environment contract before the worker
// actually tries to run an agent.
//
// The contract is the set of implicit assumptions the worker makes about its
// container image and PodSpec: that the agent CLIs (acpx, claude, ...) are on
// PATH; that git and the agentloop binary itself are launchable; that the
// credential helper installed into every clone actually returns a token; that
// HOME and the repo-data mount are writable. When any of these break silently
// — the way incident #597 broke, when a gitops PATH override put a mutable
// /data/bin dir first and dropped the interpreter symlink the helper depends
// on — an agent run does not fail loudly, it just quietly produces nothing.
//
// This package exposes a fixed catalogue of checks that can be run against the
// ambient environment. Each Check is named so a CI allowlist can pin it, and
// each Check is tagged with the Profiles that require it: worker (the full
// contract), scheduler (the leader Deployment's subset), and ci (the same
// contract as worker but with the forge-token env vars faked so an
// unauthenticated CI runner can still execute the assertions).
package doctor

import (
	"context"
	"fmt"
	"sort"
)

// Profile names a variant of the environment contract. A single Check may
// belong to more than one profile — most do.
type Profile string

const (
	// ProfileWorker asserts the worker Pod's contract: every binary the
	// per-issue Job launches must be resolvable and the credential helper
	// must return a token for each configured forge host.
	ProfileWorker Profile = "worker"

	// ProfileScheduler asserts the leader Deployment's contract: git,
	// agentloop, credential helper. The scheduler never launches acpx or an
	// agent CLI itself, so those checks are skipped.
	ProfileScheduler Profile = "scheduler"

	// ProfileCI is the same shape as ProfileWorker but the credential-helper
	// check accepts an injected marker token, so the assertions can run in an
	// unauthenticated CI runner without smuggling a real forge token in.
	ProfileCI Profile = "ci"
)

// Status is the outcome of one check.
type Status string

const (
	StatusOK   Status = "ok"
	StatusFail Status = "fail"
	StatusSkip Status = "skip"
)

// Result is one Check's outcome in the report.
type Result struct {
	Name    string `json:"name"`
	Status  Status `json:"status"`
	Detail  string `json:"detail,omitempty"`
	Err     string `json:"error,omitempty"`
	Elapsed string `json:"elapsed,omitempty"`
}

// Report is the aggregated outcome of one Run invocation.
type Report struct {
	Profile Profile  `json:"profile"`
	Results []Result `json:"results"`
}

// OK reports whether every Result is StatusOK or StatusSkip.
func (r Report) OK() bool {
	for _, res := range r.Results {
		if res.Status == StatusFail {
			return false
		}
	}
	return true
}

// Options controls what the checks assert against the ambient environment.
// Every field is intentionally required-if-relevant so the checks fail loudly
// on an unset value instead of silently guessing (see AGENTS.md).
type Options struct {
	// Hosts lists the forge hosts the credential-helper check must return a
	// non-empty credential for (e.g. "github.com", "codeberg.org"). Empty
	// list disables the credential-helper check.
	Hosts []string

	// Agents lists the agent CLI executables (by base name) that must resolve
	// on PATH under the worker profile — usually the value of Config.AllAgents()
	// (base agents plus AI tools) from the loop's acpx-config. The bin.agent
	// check is skipped when this is empty.
	Agents []string

	// Tools lists the basic CLI executables (by base name) that must resolve
	// on PATH under the worker profile — the tools agent prompts routinely
	// reach for (grep, rg, fd, gh, prek|pre-commit, ...). An entry may name
	// alternatives joined by "|" and passes if any one resolves. DefaultTools
	// returns the baseline. Empty list disables the bin.tools check.
	Tools []string

	// ShadowRoots lists directory prefixes that MUST NOT precede the resolved
	// path of any required binary on PATH. This guards against the incident
	// #597 shape: a gitops PATH override putting a mutable directory (e.g.
	// "/data/bin") ahead of the image's baked-in bin dir, which then loses a
	// symlink and silently breaks the helper.
	ShadowRoots []string

	// HomeDir is the directory the writability check probes. Defaults to
	// $HOME when empty.
	HomeDir string

	// HelperCmd is the git credential.helper value that the credential-helper
	// check would install into a clone. Defaults to '!<self> git-credential'
	// where <self> is os.Executable(). Only used by the integration variant
	// of the credential-helper check, which shells out to `git credential
	// fill` to prove git actually invokes agentloop as configured.
	HelperCmd string

	// AgentloopBin overrides os.Executable() for the bin.agentloop check.
	// Tests set this to a stub; production callers leave it empty.
	AgentloopBin string
}

// DefaultTools returns the baseline set of basic CLI tools every worker Pod
// must have on PATH. Agent prompts routinely shell out to these — a missing
// one produces a silent "the agent tried something and it errored" failure
// mode that is much harder to diagnose than a loud preflight failure. Both
// the doctor's bin.tools check and workerPreflight consume this list so the
// contract stays in one place.
//
// An entry may name alternatives joined by "|" (e.g. "prek|pre-commit"): the
// check passes when any one of them resolves, so an image that ships prek
// instead of Python's pre-commit still satisfies the contract. Both
// checkToolBins and missingBasicTools understand this syntax.
func DefaultTools() []string {
	return []string{
		"awk",
		"clickhouse-client",
		"curl",
		"fd",
		"find",
		"gh",
		"grep",
		"grpcurl",
		"gzip",
		"jq",
		"ls",
		"prek|pre-commit",
		"rg",
		"sed",
		"ssh",
		"tar",
	}
}

// Run executes every Check whose Profiles include p, in a deterministic order,
// and returns the aggregated Report. Individual Check failures are recorded as
// StatusFail entries in the Report — Run itself does not return an error.
func Run(ctx context.Context, p Profile, opts Options) Report {
	report := Report{Profile: p}
	for _, c := range checksForProfile(p) {
		res := c.run(ctx, p, opts)
		report.Results = append(report.Results, res)
	}
	return report
}

// FormatText renders a Report as a compact human-readable table. The first
// column is the check name, the second the status, the third the detail (or
// the error, on failure).
func FormatText(r Report) string {
	var b []byte
	b = append(b, fmt.Sprintf("doctor profile=%s\n", r.Profile)...)
	if len(r.Results) == 0 {
		b = append(b, "  (no checks)\n"...)
		return string(b)
	}
	width := 0
	for _, res := range r.Results {
		if len(res.Name) > width {
			width = len(res.Name)
		}
	}
	for _, res := range r.Results {
		line := fmt.Sprintf("  %-*s  %s", width, res.Name, res.Status)
		msg := res.Detail
		if res.Status == StatusFail && res.Err != "" {
			msg = res.Err
		}
		if msg != "" {
			line += "  " + msg
		}
		b = append(b, line...)
		b = append(b, '\n')
	}
	return string(b)
}

// checksForProfile returns the ordered list of checks whose Profiles include
// p. Order is derived from the catalogue's declaration order (via the sorted
// names) so a JSON report stays stable across runs.
func checksForProfile(p Profile) []Check {
	var out []Check
	for _, c := range catalogue {
		if _, ok := c.Profiles[p]; ok {
			out = append(out, c)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
