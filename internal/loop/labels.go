package loop

import (
	"sort"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/config"
)

// UrgentLabel is the issue label that moves an issue to the front of the
// processing queue, ahead of the default oldest-first ordering, and lets it
// bypass the per-prompt Concurrency cap so it starts a coding agent even when
// the prompt's slots are already full (issue #330).
const UrgentLabel = "Urgent"

// sortByPriority sorts issues so that prioritised issues come first; within
// each tier issues are ordered oldest (lowest number) first. An issue is
// prioritised when it carries the Urgent label or when it appears in hinted —
// the per-tick wake hint set the daemon fills from a webhook / UI action so the
// just-touched issue jumps the queue instead of waiting behind it (issue #448).
// hinted may be nil (no hints this tick), in which case only Urgent applies.
func sortByPriority(issues []forges.Issue, hinted map[int]bool) {
	sort.SliceStable(issues, func(i, j int) bool {
		pi := prioritised(issues[i], hinted)
		pj := prioritised(issues[j], hinted)
		if pi != pj {
			return pi
		}
		return issues[i].Number < issues[j].Number
	})
}

// prioritised reports whether the issue should jump the per-prompt queue and
// bypass the Concurrency cap this tick: either it carries the Urgent label, or
// it is named in the wake hint set.
func prioritised(issue forges.Issue, hinted map[int]bool) bool {
	return hasLabel(issue, UrgentLabel) || hinted[issue.Number]
}

// labelNames returns the issue's label names.
func labelNames(issue forges.Issue) []string {
	names := make([]string, 0, len(issue.Labels))
	for _, l := range issue.Labels {
		names = append(names, l.Name)
	}
	return names
}

// hasLabel reports whether the issue carries the named label.
func hasLabel(issue forges.Issue, name string) bool {
	for _, l := range issue.Labels {
		if l.Name == name {
			return true
		}
	}
	return false
}

// hasAny reports whether the issue carries any of the named labels.
func hasAny(issue forges.Issue, names []string) bool {
	for _, n := range names {
		if hasLabel(issue, n) {
			return true
		}
	}
	return false
}

// nonLoopLabels returns the issue's labels excluding any in the loop/ namespace.
func nonLoopLabels(issue forges.Issue) []string {
	var out []string
	for _, l := range issue.Labels {
		if isLoopLabel(l.Name) {
			continue
		}
		out = append(out, l.Name)
	}
	return out
}

func isLoopLabel(name string) bool {
	return len(name) >= len(config.LabelNamespace) && name[:len(config.LabelNamespace)] == config.LabelNamespace
}

// loopLabels returns the issue's label names in the loop/ namespace.
func loopLabels(issue forges.Issue) []string {
	var out []string
	for _, l := range issue.Labels {
		if isLoopLabel(l.Name) {
			out = append(out, l.Name)
		}
	}
	return out
}

// withLoopLabel returns the label set to write so the issue carries exactly the
// single loop/ label target (or none if target is ""), preserving all non-loop
// labels. This is the "move" used by the state machine.
func withLoopLabel(issue forges.Issue, target string) []string {
	labels := nonLoopLabels(issue)
	if target != "" {
		labels = append(labels, target)
	}
	return labels
}

// escalationLabels returns the label set to write when moving an issue to
// NeedSupervisor. Any *-in-process label is reverted to its matching InputLabel
// so that when a supervisor clears NeedSupervisor the issue already sits on an
// actionable trigger and gets picked up on the next tick with no manual relabel
// (issue #662). Every other loop/* label (InputLabel, CIGateLabel, OutputLabel)
// is preserved verbatim — those are already actionable for their respective
// polls, so NeedSupervisor alone gates further work.
//
// SupervisorLabel is appended; any non-loop label the issue carried is
// preserved. The result never contains both an *-in-process label and its
// matching InputLabel (only the InputLabel is written), enforcing the "single
// loop/* label per issue" invariant.
func (r *Runner) escalationLabels(issue forges.Issue) []string {
	return r.escalationLabelsWithRevert(issue, nil)
}

// escalationLabelsWithRevert is escalationLabels with an optional extra label
// remap layered on top of the standard *-in-process -> InputLabel reversion.
// The no-PR CI-gate watchdog uses it to also revert CIGateLabel -> InputLabel
// so that clearing NeedSupervisor lands the issue on the actionable code input
// label instead of re-entering the gate and re-arming the watchdog (issue
// #1231). extra may be nil, in which case this behaves exactly like
// escalationLabels.
func (r *Runner) escalationLabelsWithRevert(issue forges.Issue, extra map[string]string) []string {
	revert := map[string]string{}
	for _, p := range r.Repo.Prompts {
		revert[p.InProcessLabel] = p.InputLabel
	}
	for k, v := range extra {
		revert[k] = v
	}
	seen := map[string]bool{}
	var out []string
	for _, l := range labelNames(issue) {
		target := l
		if repl, ok := revert[l]; ok {
			target = repl
		}
		if seen[target] {
			continue
		}
		seen[target] = true
		out = append(out, target)
	}
	if !seen[SupervisorLabel] {
		out = append(out, SupervisorLabel)
	}
	return out
}
