package config

import (
	"embed"
	"fmt"
	"path"
)

//go:embed defaults/*.md
var defaultFS embed.FS

// DefaultNames is the closed set of built-in prompt names. plan and code are
// the default plan -> code workflow; monitoring-report is a standalone loop that
// reviews the weekly infra report (gitops#181) and alert-report is a standalone
// loop that root-causes a firing alert from a machine-generated report
// (issue #1247); sre is the OpenSRE-style loop that root-causes a firing alert
// and either opens a PR with a fix or posts an evidence-linked conclusion
// (issue #1166); retro is a standalone loop that mines recent acpx run history
// for harness gaps and files them for the planner (issue #772) — all only fire
// on issues carrying their inputLabel. Iteration order here is the order
// built-ins are appended to a loop's prompt set when not overridden.
var DefaultNames = []string{"plan", "code", "review", "monitoring-report", "alert-report", "sre", "triage", "repo-check", "retro"}

// LoadDefaultPrompt parses one of the embedded built-in prompts by name (e.g.
// "plan"). It returns an error when name is not in DefaultNames.
func LoadDefaultPrompt(name string) (*Prompt, error) {
	if !isDefaultName(name) {
		return nil, fmt.Errorf("unknown default prompt %q (known: %v)", name, DefaultNames)
	}
	virtual := path.Join("<builtin>", name+".md")
	content, err := defaultFS.ReadFile("defaults/" + name + ".md")
	if err != nil {
		return nil, fmt.Errorf("read embedded %s: %w", virtual, err)
	}
	return parsePrompt(name, virtual, content)
}

func isDefaultName(name string) bool {
	for _, n := range DefaultNames {
		if n == name {
			return true
		}
	}
	return false
}

// applyDefault resolves a `default:` front-matter directive by merging the
// embedded built-in's body / Concurrency / Timeout / Routes into p where the
// user's front-matter omitted them. The user's labels (and any explicitly set
// concurrency/timeout/etc.) always win. Mixing `default:` with an inline body
// is rejected as ambiguous.
func applyDefault(p *Prompt, fm *frontMatter, pathLabel string) error {
	if fm.Default == "" {
		return nil
	}
	if p.Body != "" {
		return fmt.Errorf("invalid %s: cannot combine a body with default: %q (drop one)", pathLabel, fm.Default)
	}
	base, err := LoadDefaultPrompt(fm.Default)
	if err != nil {
		return fmt.Errorf("invalid %s: %w", pathLabel, err)
	}
	p.Body = base.Body
	if fm.Concurrency == nil {
		p.Concurrency = base.Concurrency
	}
	if fm.Timeout == nil {
		p.Timeout = base.Timeout
	}
	if fm.MaxRestarts == nil {
		p.MaxRestarts = base.MaxRestarts
	}
	if fm.MaxTimeouts == nil {
		p.MaxTimeouts = base.MaxTimeouts
	}
	if fm.MaxOOMRetries == nil {
		p.MaxOOMRetries = base.MaxOOMRetries
	}
	if fm.MaxCIFixes == nil {
		p.MaxCIFixes = base.MaxCIFixes
	}
	if fm.MaxIssueUpdates == nil {
		p.MaxIssueUpdates = base.MaxIssueUpdates
	}
	if fm.AutoMergeLabel == "" {
		p.AutoMergeLabel = base.AutoMergeLabel
	}
	if fm.WaitingForReviewLabel == "" {
		p.WaitingForReviewLabel = base.WaitingForReviewLabel
	}
	if fm.MergeMethod == "" {
		p.MergeMethod = base.MergeMethod
	}
	if fm.MaxConflictFixes == nil {
		p.MaxConflictFixes = base.MaxConflictFixes
	}
	if fm.MergeFixConcurrency == nil {
		p.MergeFixConcurrency = base.MergeFixConcurrency
	}
	if fm.MaxUnknownMergeabilityPolls == nil {
		p.MaxUnknownMergeabilityPolls = base.MaxUnknownMergeabilityPolls
	}
	if len(fm.Routes) == 0 && len(base.Routes) > 0 {
		p.Routes = make(map[string]string, len(base.Routes))
		for k, v := range base.Routes {
			p.Routes[k] = v
		}
	}
	if fm.UpdateIssueBody == nil {
		p.UpdateIssueBody = base.UpdateIssueBody
	}
	if fm.ReportIssue == nil {
		p.ReportIssue = base.ReportIssue
	}
	if fm.Tool == "" {
		p.Tool = base.Tool
	}
	if fm.ReviewsPR == nil {
		p.ReviewsPR = base.ReviewsPR
	}
	if fm.MaxReviewCycles == nil {
		p.MaxReviewCycles = base.MaxReviewCycles
	}
	return nil
}
