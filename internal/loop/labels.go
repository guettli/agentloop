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

// sortByPriority sorts issues so that Urgent-labelled issues come first; within
// each tier issues are ordered oldest (lowest number) first.
func sortByPriority(issues []forges.Issue) {
	sort.SliceStable(issues, func(i, j int) bool {
		ui := hasLabel(issues[i], UrgentLabel)
		uj := hasLabel(issues[j], UrgentLabel)
		if ui != uj {
			return ui
		}
		return issues[i].Number < issues[j].Number
	})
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

// withExtraLabel returns the issue's labels with extra appended (deduped).
// All labels, including any loop/* label, are preserved so a supervisor
// escalation does not erase the state the issue failed from — the supervisor
// can see at a glance which step (InputLabel, InProcessLabel, ...) it broke
// at. Re-processing of escalated issues is prevented elsewhere by skipping
// any issue that carries NeedSupervisor, not by stripping its loop/* label.
func withExtraLabel(issue forges.Issue, extra string) []string {
	labels := labelNames(issue)
	for _, l := range labels {
		if l == extra {
			return labels
		}
	}
	return append(labels, extra)
}
