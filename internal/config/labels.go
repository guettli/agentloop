package config

// LabelSets is a loop's label vocabulary, derived once from its prompt
// configs, so every consumer decides what a loop/* label *means* from the same
// source of truth.
//
// Before #1180 two classifiers answered "is this a terminal output label?"
// independently: internal/webui.ClassifyWait read the configured labels, while
// internal/loop's timeline classifier guessed from the "plan"/"code" + "-done"
// spelling. A custom step's output label (e.g. loop/repo-check-done) or a
// renamed one (loop/code-finished) was therefore bucketed as "waiting for
// human" in the kanban column yet "waiting for agent" in the issue-body chip.
// Deriving both classifiers from LabelSets keeps their verdicts from drifting.
type LabelSets struct {
	// input holds every prompt's InputLabel.
	input map[string]bool
	// inProcess holds every prompt's InProcessLabel.
	inProcess map[string]bool
	// terminal holds every prompt's OutputLabel and QuestionsLabel — the
	// post-run labels on which the next move is a human's (approve the plan,
	// merge/close the code, answer the plan's open questions), not the agent's.
	terminal map[string]bool
	// ciGate holds every prompt's CIGateLabel.
	ciGate map[string]bool
}

// NewLabelSets builds the label vocabulary for a loop from its prompts. Empty
// label strings (an unconfigured slot on a zero Prompt) are skipped so they
// never insert "" into any set.
func NewLabelSets(prompts []*Prompt) LabelSets {
	s := LabelSets{
		input:     make(map[string]bool, len(prompts)),
		inProcess: make(map[string]bool, len(prompts)),
		terminal:  make(map[string]bool, 2*len(prompts)),
		ciGate:    make(map[string]bool, len(prompts)),
	}
	for _, p := range prompts {
		if p == nil {
			continue
		}
		addLabel(s.input, p.InputLabel)
		addLabel(s.inProcess, p.InProcessLabel)
		addLabel(s.terminal, p.OutputLabel)
		addLabel(s.terminal, p.QuestionsLabel)
		addLabel(s.ciGate, p.CIGateLabel)
	}
	return s
}

func addLabel(m map[string]bool, label string) {
	if label != "" {
		m[label] = true
	}
}

// IsAgentOwned reports whether label is an InputLabel or InProcessLabel — the
// labels whose presence on an issue means the loop still owes the next move.
func (s LabelSets) IsAgentOwned(label string) bool {
	return s.input[label] || s.inProcess[label]
}

// IsTerminal reports whether label is a post-run OutputLabel or QuestionsLabel
// on which the next move is a human's.
//
// The `&& !s.IsAgentOwned` guard is defensive: Repo.validate() rejects a config
// in which one label string fills two roles (e.g. one prompt's OutputLabel that
// is also another's InputLabel), so a validated loop never reaches here with a
// dual-role label. NewLabelSets is a pure helper that does not assume
// validation ran, so if a label somehow is both, the agent still owes the next
// move and the label is not treated as terminal.
func (s LabelSets) IsTerminal(label string) bool {
	return s.terminal[label] && !s.IsAgentOwned(label)
}

// IsCIGate reports whether label is a prompt's CIGateLabel.
func (s LabelSets) IsCIGate(label string) bool {
	return s.ciGate[label]
}

// HasTerminal reports whether any currently-active label is terminal.
func (s LabelSets) HasTerminal(active map[string]bool) bool {
	for label := range active {
		if s.IsTerminal(label) {
			return true
		}
	}
	return false
}

// HasCIGate reports whether any currently-active label is a CI gate.
func (s LabelSets) HasCIGate(active map[string]bool) bool {
	for label := range active {
		if s.IsCIGate(label) {
			return true
		}
	}
	return false
}

// AgentOwnedSet returns the union of every InputLabel and InProcessLabel as a
// fresh map. internal/webui.agentLabelsFor returns it and passes it into
// ClassifyWait as the "loop still owes the next move" set, so this method is the
// single definition of "agent-owned" shared with the timeline classifier's
// IsAgentOwned.
func (s LabelSets) AgentOwnedSet() map[string]bool {
	m := make(map[string]bool, len(s.input)+len(s.inProcess))
	for label := range s.input {
		m[label] = true
	}
	for label := range s.inProcess {
		m[label] = true
	}
	return m
}
