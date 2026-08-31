package webui

// Live in-progress status for a repo chat (issue #1288). While the agent
// answers a chat's latest message the thread would otherwise sit on the user's
// message for a few minutes with no feedback, which reads as "hanging". This
// projects the run's acpx output stream into a coarse activity strip
// (RepoChatView.run) the UI polls alongside the messages, so the chat shows
// what the agent is doing — the current tool, or that it is writing the reply —
// without waiting for the run to finish.
//
// It is deliberately a projection, not a token stream: the same 3s
// GET .../chats/{chatId}?since= poll that tails messages carries it, so there
// is no new transport. The heavy lifting (parse output.json) reuses the
// transcript cache the per-run detail page already primes.

import (
	"path/filepath"
	"strconv"
	"strings"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/runstore"
	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// repoChatAgentDirName is the subdir under a chat's directory that holds the
// loop lane's private agent state, including the lock. It mirrors the
// constant of the same purpose in internal/loop/repochat.go — the two name the
// same on-disk path from opposite sides of the leader.
const repoChatAgentDirName = "agent"

// repoChatLockFile is the loop lane's lock basename (internal/lock's default),
// kept under the chat's agent/ subdir.
const repoChatLockFile = "agent.lock"

// repoChatActivitySteps bounds how many trailing activity steps the strip
// carries, so a long run's strip stays small on every poll.
const repoChatActivitySteps = 6

// repoChatStepTitleMax caps a step title's length so one giant tool title or
// assistant paragraph cannot bloat the poll payload.
const repoChatStepTitleMax = 140

// repoChatRunView projects the live agent run answering a chat's latest message
// into its wire shape, or nil when no run currently owns the chat lock. A nil
// return is the idle case: either nothing is running, or the run just finished
// and finalizeRepoChatRun has already (or is about to) append the reply.
func (d *Data) repoChatRunView(loopName, chatID string) *apiv1.RepoChatRunView {
	lockPath := filepath.Join(repoChatDir(d.DataDir, loopName, chatID), repoChatAgentDirName, repoChatLockFile)
	info, ok, err := lock.Read(lockPath)
	if err != nil || !ok {
		return nil
	}
	// A present lock means the loop's chat lane has a run in flight for this
	// chat; its finalize sweep (scanRepoChats) is the authority that removes the
	// lock once the run is done, every tick. We deliberately do NOT gate on
	// lock.Live in general: in the Kubernetes topology the worker runs in a
	// separate pod and the lock carries no PID (the dispatcher writes
	// lock.Info{Match: jobName}), so a /proc-based liveness probe here would
	// report every real run as dead and blank the strip — the exact case this
	// feature exists for. Only in local mode does the lock carry a PID, and a
	// dead PID there is a stale lock the sweep has not yet reaped, so treat that
	// (and only that) as idle.
	if info.PID > 0 && !lock.Live(info) {
		return nil
	}
	// The lock is live, so a run is in flight. Resolve its run dir via the same
	// synthetic key the loop dispatched under (runstore.ChatRunKey) and project
	// whatever the stream shows so far.
	view := &apiv1.RepoChatRunView{Phase: apiv1.RepoChatRunViewPhaseStarting}
	metaDir := filepath.Join(d.DataDir, loopName, runstore.ChatRunsDirName,
		strconv.Itoa(runstore.ChatRunKey(chatID))+MetaSuffix)
	runDir, hasRun, err := meta.New(metaDir).LatestRunDir()
	if err != nil || !hasRun {
		return view // lock live but no run dir yet → "starting"
	}
	if start, ok := runStartFromName(filepath.Base(runDir)); ok {
		view.StartedAt = &start
	}
	tr, err := d.readTranscript(runDir)
	if err != nil {
		return view
	}
	applyRepoChatActivity(view, tr)
	return view
}

// applyRepoChatActivity fills a run view's phase and steps from a parsed
// transcript. Split out so it can be unit-tested without staging a lockfile.
func applyRepoChatActivity(view *apiv1.RepoChatRunView, tr agent.Transcript) {
	view.Phase = repoChatPhase(tr)
	if steps := repoChatSteps(tr); len(steps) > 0 {
		view.Steps = &steps
	}
}

// repoChatPhase classifies what the agent is doing at the tail of the stream:
//   - starting: no entries yet (worker up, agent has emitted nothing)
//   - tool:     a tool call is in flight (the last tool call is non-terminal)
//   - writing:  the last content entry is an assistant message (emitting reply)
//   - thinking: running, none of the above (e.g. tools all done, no text yet)
func repoChatPhase(tr agent.Transcript) apiv1.RepoChatRunViewPhase {
	if len(tr.Entries) == 0 {
		return apiv1.RepoChatRunViewPhaseStarting
	}
	if _, running := tr.LastRunningTool(); running {
		return apiv1.RepoChatRunViewPhaseTool
	}
	// Walk back to the last content entry (message or tool). An assistant
	// message at the tail means the agent is writing its reply; anything else
	// (a completed tool) means it is between steps.
	for i := len(tr.Entries) - 1; i >= 0; i-- {
		switch tr.Entries[i].Kind {
		case agent.EntryAgentMessage:
			if strings.TrimSpace(tr.Entries[i].Text) != "" {
				return apiv1.RepoChatRunViewPhaseWriting
			}
		case agent.EntryToolCall:
			return apiv1.RepoChatRunViewPhaseThinking
		}
	}
	return apiv1.RepoChatRunViewPhaseThinking
}

// repoChatSteps maps the trailing tool-call and assistant-message entries to
// the activity strip, oldest-first, capped at repoChatActivitySteps. Thoughts,
// user messages, errors and the terminal result are skipped — the strip shows
// what the agent did, not the protocol scaffolding.
func repoChatSteps(tr agent.Transcript) []apiv1.RepoChatActivityStep {
	steps := make([]apiv1.RepoChatActivityStep, 0, repoChatActivitySteps)
	for _, e := range tr.Entries {
		switch e.Kind {
		case agent.EntryToolCall:
			title := clampTitle(firstNonEmpty(e.Title, e.Tool))
			if title == "" {
				continue
			}
			step := apiv1.RepoChatActivityStep{Kind: apiv1.RepoChatActivityStepKindTool, Title: title}
			if e.Status != "" {
				st := e.Status
				step.Status = &st
			}
			steps = append(steps, step)
		case agent.EntryAgentMessage:
			title := clampTitle(collapseWS(e.Text))
			if title == "" {
				continue
			}
			steps = append(steps, apiv1.RepoChatActivityStep{
				Kind:  apiv1.RepoChatActivityStepKindMessage,
				Title: title,
			})
		}
	}
	if len(steps) > repoChatActivitySteps {
		steps = steps[len(steps)-repoChatActivitySteps:]
	}
	return steps
}

// firstNonEmpty returns the first argument whose trimmed value is non-empty.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

// collapseWS flattens all runs of whitespace (including newlines) to a single
// space so a multi-line assistant chunk renders as one strip line.
func collapseWS(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// clampTitle bounds a step title to repoChatStepTitleMax runes, appending an
// ellipsis when it truncates. Rune-aware so it never splits a multibyte glyph.
func clampTitle(s string) string {
	r := []rune(s)
	if len(r) <= repoChatStepTitleMax {
		return s
	}
	return strings.TrimSpace(string(r[:repoChatStepTitleMax])) + "…"
}
