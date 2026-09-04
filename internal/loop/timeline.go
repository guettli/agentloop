package loop

import (
	"sort"
	"time"

	"github.com/guettli/agentloop/internal/config"
)

// Timeline derives a per-issue history of label transitions and agent runs and
// classifies the wait between events. It is the pure-Go core that powers the
// agentloop:timeline managed block (see timeline_render.go) and the Web UI's
// per-issue timeline strip (see internal/webui). All inputs come from sources
// that already exist on disk or the forge (run directories, label-event
// timeline) — no extra persistence is introduced.

// EventKind tags one entry on the issue's recorded history. It is intentionally
// coarse: the timeline shows the user *what* happened (label change, run
// start/end) and *why the gap that followed mattered* (a wait reason),
// not every internal bookkeeping write.
type EventKind int

const (
	// EventLabelAdded is a "labeled" entry from the forge timeline (or the
	// initial label set when timeline data is unavailable).
	EventLabelAdded EventKind = iota
	// EventLabelRemoved is an "unlabeled" entry from the forge timeline.
	EventLabelRemoved
	// EventRunStart is the start time of one run-XXXX directory on disk.
	EventRunStart
	// EventRunEnd is the end time of a finished run, taken from run-stats.json.
	// Runs without a recorded end (in-flight or older runs without stats) emit
	// no end event, leaving the timeline open through the trailing segment.
	EventRunEnd
	// EventIssueClosed is the issue's closed-at time. Emitted only when the
	// issue is closed so the trailing segment terminates instead of running to
	// "now".
	EventIssueClosed
)

// String returns the kebab-case form used in the on-disk timeline cache and
// the OpenAPI enum. The disk format and the SPA both consume this exact
// vocabulary, so changes here ripple to both — keep them aligned.
func (k EventKind) String() string {
	switch k {
	case EventLabelAdded:
		return "label-added"
	case EventLabelRemoved:
		return "label-removed"
	case EventRunStart:
		return "run-start"
	case EventRunEnd:
		return "run-end"
	case EventIssueClosed:
		return "issue-closed"
	}
	return "unknown"
}

// Event is one entry in the issue's chronological history. Label / RunName /
// Success / RateLimited are only set when the EventKind makes them meaningful;
// consumers MUST check Kind before reading them.
type Event struct {
	Kind    EventKind
	At      time.Time
	Label   string // EventLabelAdded / EventLabelRemoved
	RunName string // EventRunStart / EventRunEnd (the run-XXXX dir basename)
	Success bool   // EventRunEnd (true = the run reported Success)
	// RateLimited is set on EventRunEnd for a failed run that finishOne
	// classified as an Anthropic quota event (see rateLimitWait). The
	// timeline distinguishes these from real agent failures so retros and
	// operators can tell a transient quota miss from an actionable crash
	// (issue #938). Always false when Success is true.
	RateLimited bool
}

// WaitReason is the classification of the gap between two consecutive events.
// The set is deliberately small so the UI can render a colour chip per reason
// without an open-ended legend.
type WaitReason string

const (
	// WaitForDecision: a human (or external system) must move the state on.
	// Typical cases: plan-done waiting for the operator to flip to code, or a
	// finished code run waiting to be merged/closed.
	WaitForDecision WaitReason = "waiting-for-decision"
	// WaitForAgent: agentloop is responsible for the next move but has not
	// dispatched a run yet (scheduler cooldown, retry backoff, queue).
	WaitForAgent WaitReason = "waiting-for-agent"
	// WaitForCI: a code run succeeded and the prompt holds the issue in a CI
	// gate until the PR's CI lands.
	WaitForCI WaitReason = "waiting-for-ci"
	// AgentRanOk: a completed run that ended in EventRunEnd with Success=true.
	// Distinct from AgentRunning so a closed historical row reads "✅ agent
	// ran" instead of the live "▶️ agent running" chip, which used to apply
	// to both shapes and led readers to think a finished run was still in
	// flight (issue #514).
	AgentRanOk WaitReason = "agent-ran-ok"
	// AgentRanFailed: a completed run that ended in EventRunEnd with
	// Success=false. Same motivation as AgentRanOk — the next row tells the
	// truth via "agent run failed", but the chip on the run-start row should
	// reflect the outcome so a reader is not misled by the running indicator.
	AgentRanFailed WaitReason = "agent-ran-failed"
	// AgentRanRateLimited: a completed run that ended in EventRunEnd with
	// Success=false and RateLimited=true — the failure was an Anthropic
	// quota event that parked the loop in cooldown instead of escalating.
	// Distinct from AgentRanFailed so retros and dashboards can filter out
	// quota noise vs. real crashes in one query, and so an operator scanning
	// the timeline immediately sees whether an issue is "stuck against
	// Anthropic" vs. "actually broken" (issue #938).
	AgentRanRateLimited WaitReason = "agent-ran-rate-limited"
	// AgentRunning: an agent run is in flight — the trailing segment after
	// an EventRunStart that has no matching EventRunEnd recorded yet. The
	// timeline shows this gap as live work up to "now". Completed runs use
	// AgentRanOk / AgentRanFailed instead.
	AgentRunning WaitReason = "agent-running"
)

// Segment is one stretch between two consecutive events. The reason classifies
// what the issue was waiting on during that stretch. The trailing segment for
// an open issue terminates at "now" — BuildTimeline's caller passes it in so
// tests can pin the clock.
type Segment struct {
	From   time.Time
	To     time.Time
	Reason WaitReason

	// FromEvent / ToEvent are the events that bracket this segment. The
	// renderer surfaces FromEvent on the timeline row so a reader sees "after
	// X, waited Y for Z" without having to scroll up.
	FromEvent Event
	ToEvent   Event
}

// Duration is the wall-clock length of the segment. It is the only derived
// field the Web UI needs, exposed here so the SPA does not have to repeat the
// arithmetic.
func (s Segment) Duration() time.Duration { return s.To.Sub(s.From) }

// BuildTimeline orders the events chronologically, replays the label
// add/remove stream to know which labels were active at every cut, and emits
// one Segment per gap between *distinct timestamps*. Events that share a
// timestamp (e.g. an unlabeled / labeled pair the forge records together
// when the state machine moves a label) are collapsed into a single
// transition so the timeline does not contain zero-duration noise segments.
//
// `now` is appended as a synthetic terminator when the last event is not an
// EventIssueClosed: an open issue's trailing segment ends at "now", not at
// the last event. Pass a zero time to suppress the trailing segment when the
// caller only wants the closed history (e.g. a closed issue snapshot).
//
// `sets` is the loop's label vocabulary (see config.NewLabelSets): the
// classifier consults it to decide what each loop/* label means — which are
// terminal output labels the next move is a human's, and which are CI gates —
// instead of guessing from the label spelling (#1180).
//
// The function does not mutate its input slice.
func BuildTimeline(events []Event, now time.Time, sets config.LabelSets) []Segment {
	if len(events) == 0 {
		return nil
	}
	sorted := make([]Event, len(events))
	copy(sorted, events)
	sort.SliceStable(sorted, func(i, j int) bool {
		if !sorted[i].At.Equal(sorted[j].At) {
			return sorted[i].At.Before(sorted[j].At)
		}
		return eventOrder(sorted[i].Kind) < eventOrder(sorted[j].Kind)
	})

	// Group events that share a timestamp into transitions: every transition
	// is what the state machine looks like at one moment in time. Segments
	// connect consecutive transitions, never two events within the same
	// transition.
	transitions := groupTransitions(sorted)

	// Find any open trailing transition. A closed issue or an explicit
	// non-zero "now" both terminate the timeline; otherwise the trailing
	// segment is suppressed.
	if term, ok := terminatorFor(sorted, now); ok {
		transitions = append(transitions, []Event{term})
	}

	// Replay label events into a single state map so classifySegment can ask
	// "is loop/code-ci-pending currently set?" at any point in time. The map
	// is mutated in lock-step with the for loop so the classifier sees the
	// active set as it was *between* prev and next.
	active := map[string]bool{}
	var segs []Segment
	for i := range len(transitions) - 1 {
		prev := transitions[i]
		next := transitions[i+1]
		for _, e := range prev {
			applyLabelEvent(active, e)
		}
		fromEvent := headlineEvent(prev)
		toEvent := headlineEvent(next)
		reason := classifySegment(fromEvent, toEvent, active, sets)
		segs = append(segs, Segment{
			From:      fromEvent.At,
			To:        toEvent.At,
			Reason:    reason,
			FromEvent: fromEvent,
			ToEvent:   toEvent,
		})
	}
	return segs
}

// groupTransitions partitions a chronologically sorted event slice into
// per-timestamp transitions. Order inside a group is preserved (and matches
// the sort key in BuildTimeline), so the headline event for a group is
// stable across calls.
func groupTransitions(sorted []Event) [][]Event {
	var groups [][]Event
	var cur []Event
	for _, e := range sorted {
		if len(cur) > 0 && !cur[len(cur)-1].At.Equal(e.At) {
			groups = append(groups, cur)
			cur = nil
		}
		cur = append(cur, e)
	}
	if len(cur) > 0 {
		groups = append(groups, cur)
	}
	return groups
}

// headlineEvent picks the event that best characterises the transition as a
// whole — preferring forward-going kinds (LabelAdded, RunStart, RunEnd,
// IssueClosed) over LabelRemoved, which is the bookkeeping half of a "move
// the label" pair. The chosen event is what the renderer surfaces in the
// timeline row, so users see "after plan-done was set, we waited 30m for
// the decision" instead of "after loop/plan was removed, we waited 30m".
func headlineEvent(group []Event) Event {
	best := group[0]
	bestRank := headlineRank(best.Kind)
	for _, e := range group[1:] {
		r := headlineRank(e.Kind)
		if r < bestRank {
			best = e
			bestRank = r
		}
	}
	return best
}

// headlineRank orders event kinds so the lower-ranked one wins the
// headline pick: LabelAdded beats LabelRemoved (it conveys the new state),
// RunStart/RunEnd beat label events (a run is a more concrete moment than
// the bookkeeping label move that wraps it), and IssueClosed dominates all
// (it terminates the timeline).
func headlineRank(k EventKind) int {
	switch k {
	case EventIssueClosed:
		return 0
	case EventRunEnd:
		return 1
	case EventRunStart:
		return 2
	case EventLabelAdded:
		return 3
	case EventLabelRemoved:
		return 4
	}
	return 5
}

// eventOrder breaks ties between two events that share a timestamp so the
// resulting order is deterministic and the classifier sees a sensible "before
// after" pair. Label changes come first (they describe the state under which
// runs happen), then run start/end, then the issue close marker.
func eventOrder(k EventKind) int {
	switch k {
	case EventLabelAdded:
		return 0
	case EventLabelRemoved:
		return 1
	case EventRunStart:
		return 2
	case EventRunEnd:
		return 3
	case EventIssueClosed:
		return 4
	}
	return 5
}

// terminatorFor returns the event that should close the timeline's trailing
// segment, or hasTerminator=false when the trailing segment must be omitted.
// An explicit EventIssueClosed in the input wins; otherwise a non-zero `now`
// produces a synthetic open-ended terminator with no kind-specific fields set.
func terminatorFor(events []Event, now time.Time) (Event, bool) {
	for _, e := range events {
		if e.Kind == EventIssueClosed {
			// The closed event is already part of the input — no synthetic
			// terminator is needed.
			return Event{}, false
		}
	}
	if now.IsZero() {
		return Event{}, false
	}
	return Event{Kind: EventIssueClosed, At: now}, true
}

// applyLabelEvent mutates active to reflect a single label add/remove. Run
// events do not change the label set.
func applyLabelEvent(active map[string]bool, e Event) {
	switch e.Kind {
	case EventLabelAdded:
		active[e.Label] = true
	case EventLabelRemoved:
		delete(active, e.Label)
	}
}

// classifySegment is the deterministic mapping from (prev, next, active
// labels, label vocabulary) to a WaitReason. The classifier consults the
// *active label set at the moment of prev*, never the labels at prev's own
// moment of addition — so "loop/code-ci-pending is currently set" is a
// sufficient condition without having to look back through the event history.
//
// `sets` supplies the loop's configured label meanings (#1180). Terminal
// output labels and CI gates used to be recognised by their "plan"/"code" +
// "-done" / "-ci-pending" spelling, which silently missed any custom step
// (loop/repo-check-done) or renamed label (loop/code-finished); ClassifyWait
// in internal/webui always read the configured labels, so the two views
// disagreed. Both now derive their verdict from LabelSets.
func classifySegment(prev, next Event, active map[string]bool, sets config.LabelSets) WaitReason {
	// A completed run (start → matching end) reports its outcome instead of
	// the live "running" chip: the chip on a closed historical row used to
	// read identically to an in-flight one, which misled readers into
	// thinking a finished run was still active (issue #514).
	if prev.Kind == EventRunStart && next.Kind == EventRunEnd {
		if next.Success {
			return AgentRanOk
		}
		if next.RateLimited {
			return AgentRanRateLimited
		}
		return AgentRanFailed
	}

	// Genuinely in-flight run: a run-start with no recorded end yet. The
	// trailing segment runs up to "now" and is the only shape that still
	// renders as "agent-running".
	if prev.Kind == EventRunStart {
		return AgentRunning
	}

	// Escalated to a human: while SupervisorLabel (NeedSupervisor) is set the
	// scheduler skips the issue entirely — no agent will move it until a human
	// clears the label. So the gap is a human wait, not scheduler latency;
	// without this branch it fell through to the WaitForAgent default and the
	// top-of-issue "Current state:" chip mislabelled a parked issue as
	// "waiting for agent" (issue #704). This dominates the CI gate too: a
	// NeedSupervisor'd issue is waiting for the human, not for CI.
	if active[SupervisorLabel] {
		return WaitForDecision
	}

	// CI gate: a successful code run is held in a CIGateLabel until CI lands.
	// The gate label is applied via the forge API after the run finishes, so
	// the two events carry timestamps from independent clocks and rarely group
	// into the same transition. That yields two shapes for the trailing CI
	// wait, mirroring the terminal-label branches below: the run-end is the
	// later event (this branch), or the gate-label add is the later event (the
	// EventLabelAdded branch). Both must classify as WaitForCI, otherwise a
	// gate-parked issue whose gate label was recorded after the run-end falls
	// through to the WaitForAgent default and the chip disagrees with the
	// web-ui column (#1180 follow-up).
	if prev.Kind == EventRunEnd && prev.Success && sets.HasCIGate(active) {
		return WaitForCI
	}
	if prev.Kind == EventLabelAdded && sets.IsCIGate(prev.Label) {
		return WaitForCI
	}

	// A successful run whose transition has already applied a terminal output
	// label parks the issue on that label — the next move is the operator's,
	// not the agent's. classifySegment sees this shape when the run-end event
	// is timestamped after the label move (the common real-world ordering;
	// the EventLabelAdded branch below only fires when the output label
	// happens to be the later of the two events, e.g. issue #644).
	if prev.Kind == EventRunEnd && prev.Success && sets.HasTerminal(active) {
		return WaitForDecision
	}

	// A terminal output label was the event that opened this segment (the
	// label move is the later of the two events): the next move is a human's,
	// whatever the step. Before #1180 this only recognised plan-done and
	// code-done by spelling, so a custom step (loop/repo-check-done) or a
	// renamed output label (loop/code-finished) fell through to the
	// waiting-for-agent default and mislabelled the top-of-issue chip.
	if prev.Kind == EventLabelAdded && sets.IsTerminal(prev.Label) {
		return WaitForDecision
	}

	// Any other gap belongs to the agent: it is scheduler latency, the
	// run-end → next run-start backoff after a failure, or the time between
	// a fresh InputLabel and the dispatcher picking the issue up.
	return WaitForAgent
}
