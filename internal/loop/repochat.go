package loop

// Repo-scoped chat lane (issue #1040). A repo chat (issue #1023) is a private
// conversation attached to the repository rather than to a forge issue; the
// persistence + API + UI shipped first and this lane wires the agent in.
//
// Like the mention-answer lane (mentions.go) it is independent of the label
// state machine and of any forge issue: a repo chat has no issue number, so it
// cannot ride the InputLabel/InProcessLabel machinery. It owns its own lock
// (agent.lock under the chat's agent/ subdir) and its own on-disk run state,
// all keyed by the chat id — never by an issue number.
//
// The conversation is read-only Q&A: the agent reads the checked-out code and
// answers, and is told not to push a branch, open a PR or touch the tracker.
// One run per chat is in flight at a time; a user message that lands mid-run
// is folded into the next turn (the same "advance deliveredSeq after dispatch"
// contract the per-issue chat uses, issue #851).

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/clone"
	"github.com/guettli/agentloop/internal/gitcred"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/runstore"
)

// repoChatsDirName is the per-loop directory that holds every repo-scoped
// chat, mirroring the webui side (internal/webui/repochat.go). It is a sibling
// of the issues/ tree.
const repoChatsDirName = "chats"

// repoChatAgentDirName is the subdir under a chat's directory that holds the
// lane's private agent state: the run directories, the meta key files and the
// lock. Kept out of the chat dir's top level so it never collides with the
// webui-owned info.json / thread.json / messages.jsonl.
const repoChatAgentDirName = "agent"

// repoChatCloneDirName is the chat's working tree — a fresh, discarded-after-run
// clone the agent reads to answer.
const repoChatCloneDirName = "clone"

// repoChatKeyBase offsets the synthetic issue number a repo-chat run is
// dispatched under. The Kubernetes worker requires --issue > 0 (runissue.go)
// and the number is stamped into the worker Job name, its issue label and its
// optional per-issue Secret refs, so it must be a positive integer that cannot
// collide with a real forge issue number. Basing it at two billion puts it far
// above any real issue number a tracker will ever mint while staying well
// inside int range. It also routes the run's artifacts under the runstore's
// chat-runs/ keyspace (runstore.ReservedChatKeyBase): the PV-free worker fetches
// its prompt and writes its output through the gRPC runstore, which only accepts
// run dirs shaped <loop>/{issues,chat-runs}/<n>.meta/run-<ts>. The clone and
// lock stay keyed by the chat id.
const repoChatKeyBase = runstore.ReservedChatKeyBase

// repoChatFailureNote is the generic fallback appended to the thread as a
// system message when a run produced no usable reply and we cannot recognise
// the cause, so the human learns their message was not answered instead of
// watching it vanish silently.
const repoChatFailureNote = "The agent run did not produce a reply. Please send your message again to retry."

// The cause-specific notes below are appended in repoChatFailureNote's place
// when a failed run matches a class we recognise (issue #1290). The point of
// naming the cause is that "resend to retry" is wrong advice for an expired
// credential — a resend hits the same wall until an operator re-authenticates —
// so the auth note steers the human to the one action that helps.
const (
	repoChatAuthNote  = "The agent could not authenticate — the Claude credentials look expired or revoked. Every run is blocked until an operator re-authenticates, so resending now will not help. Ask an operator to refresh the credentials, then resend your message."
	repoChatCrashNote = "The agent run was interrupted before it finished (the worker was killed or restarted). Please send your message again to retry."
	// repoChatInfraNote is used when the dispatcher classifies the failure as an
	// infra start failure — the worker never reached the agent (a Pod that would
	// not pull, mount or schedule). There is no agent-side result to read in that
	// case, so repoChatFailureText cannot name it; this note tells the human the
	// fault was infrastructure, not their message, and a resend usually clears it.
	repoChatInfraNote     = "The agent run could not start due to a temporary infrastructure problem (the worker never began). Please send your message again to retry."
	repoChatRateLimitNote = "The agent hit a rate or quota limit. Please wait a little, then send your message again to retry."
	// repoChatMalformedNoteFmt is used when the run succeeded but its reply was
	// the model's raw tool-call framing rather than prose (issue #1413). The
	// reply is rejected instead of appended, so the human must learn it was
	// rejected — a vanished reply is the failure mode #1413 is about. A resend
	// does help: the leak is a per-run model slip, not a standing block.
	repoChatMalformedNoteFmt = "The agent's reply was rejected: it leaked raw tool-call markup (`%s`) instead of an answer. Please send your message again to retry."
	repoChatTransientNote    = "The agent run hit a transient error (a timeout or a temporary upstream hiccup). Please send your message again to retry."
	// repoChatErrorNotePrefix leads a note that quotes the first line of a
	// clean agent error (a tool error, a refused prompt): the cause is not one
	// of the retry-able classes above, so the human sees what went wrong rather
	// than a blanket "resend".
	repoChatErrorNotePrefix = "The agent run failed before producing a reply: "
)

// repoChatFailureText classifies a repo-chat run that produced no usable reply
// and returns the system note to append. hasRun is false when the chat has no
// run directory yet (nothing dispatched). The classifiers are the same ones the
// per-issue lane routes on (authFailure / rateLimitFailure / Result.Crashed /
// agent.TransientError) so both surfaces agree on what a given failure means.
// The self-clearing classes are checked before the crash: a failure that killed
// the agent before it wrote a terminal result also looks like a crash
// (Result.Crashed), and "reconnect" / "wait for the reset" is the advice that
// matters, so they must win the tie (issues #733, #1290, #792).
func repoChatFailureText(runDir string, hasRun bool) string {
	if !hasRun {
		return repoChatFailureNote
	}
	res, err := agent.ReadResult(runDir)
	if err != nil {
		return repoChatFailureNote
	}
	if _, isAuth := authFailure(res, runDir); isAuth {
		return repoChatAuthNote
	}
	// Rate/quota limits are neither auth nor transient (TransientError does not
	// match the 429/quota wording), but a resend after the reset does help — so
	// they get their own retry-able note rather than falling through to the raw
	// error quote below. Classified through rateLimitFailure, not IsRateLimit,
	// so a quota error that only reached stderr behind acpx's startup wrapper
	// gets the "try again after the reset" advice instead of "resend now"
	// (issue #792).
	//
	// It beats the crash check for the same reason auth does: a quota error can
	// kill the agent before it writes a terminal result, so the run looks
	// crashed too — and telling a user to resend immediately into a closed quota
	// window is the one piece of advice guaranteed to fail. finishOne parks such
	// a run rather than retrying it; both surfaces must agree.
	if _, ok := rateLimitFailure(res, runDir, time.Now()); ok {
		return repoChatRateLimitNote
	}
	if res.Crashed {
		return repoChatCrashNote
	}
	if agent.TransientError(res.ErrorMessage) {
		return repoChatTransientNote
	}
	if msg := firstLine(res.ErrorMessage); msg != "" {
		return repoChatErrorNotePrefix + msg
	}
	return repoChatFailureNote
}

// firstLine returns the first non-blank line of s, trimmed, or "" when s is
// blank. It keeps a multi-line agent error from spilling a wall of text into
// the chat thread — the leading line carries the cause.
func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return t
		}
	}
	return ""
}

// repoChatKey derives a stable, positive synthetic issue number from a chat id
// (see repoChatKeyBase). It is used only as agent.Issue.Number. The derivation
// lives in runstore.ChatRunKey so the web UI resolves the identical
// chat-runs/<key>.meta dir the loop dispatches under (issue #1040).
func repoChatKey(chatID string) int {
	return runstore.ChatRunKey(chatID)
}

// repoChatsRoot is <dataDir>/<loop>/chats. r.IssuesDir is
// <dataDir>/<loop>/issues, so its parent is <dataDir>/<loop>.
func (r *Runner) repoChatsRoot() string {
	return filepath.Join(filepath.Dir(r.IssuesDir), repoChatsDirName)
}

// repoChatDir is <dataDir>/<loop>/chats/<chatId>.
func (r *Runner) repoChatDir(chatID string) string {
	return filepath.Join(r.repoChatsRoot(), chatID)
}

// repoChatStore reads/writes the very thread.json + messages.jsonl the webui
// persists for this chat (no chat/ subdir — see newChatStoreAt).
func (r *Runner) repoChatStore(chatID string) *chatStore {
	return newChatStoreAt(r.repoChatDir(chatID))
}

// repoChatMeta is the lane's private key-value + run-directory store. It roots
// at the loop's chat-runs/<key>.meta subtree — NOT under the chat dir — so the
// run directory matches the gRPC runstore keyspace the PV-free worker speaks
// (see repoChatKeyBase). The synthetic key routes it clear of the issues/ tree
// and its per-issue enumerators (runstore.ReservedChatKeyBase).
func (r *Runner) repoChatMeta(chatID string) *meta.Store {
	dir := filepath.Join(filepath.Dir(r.IssuesDir), runstore.ChatRunsDirName,
		strconv.Itoa(repoChatKey(chatID))+metaSuffix)
	return meta.New(dir)
}

// repoChatCloneDir is the chat's discarded-after-run working tree.
func (r *Runner) repoChatCloneDir(chatID string) string {
	return filepath.Join(r.repoChatDir(chatID), repoChatCloneDirName)
}

// repoChatLockPath is the lane's lock file, kept under the agent/ subdir so it
// is distinct from the per-issue agent.lock.
func (r *Runner) repoChatLockPath(chatID string) string {
	return filepath.Join(r.repoChatDir(chatID), repoChatAgentDirName, lockFile)
}

// repoChatSession is the stable acpx session name for a repo chat. Stable per
// chat so successive turns resume the same conversation.
func (r *Runner) repoChatSession(chatID string) string {
	return fmt.Sprintf("agentloop-%s-repochat-%s", r.Repo.Name, chatID)
}

// repoChatURL is the AgentLoop UI link for a repo chat.
func (r *Runner) repoChatURL(chatID string) string {
	return fmt.Sprintf("%s/repos/%s/chat/%s", uiLinkBaseURL, r.Repo.Name, chatID)
}

// scanRepoChats runs the repo-scoped chat lane once per tick: for every chat
// under <dataDir>/<loop>/chats it finalizes a completed agent run (appending
// the reply to the thread) and then dispatches a fresh run when the human has
// a pending message and no run is live. Disabled when Chat.Enabled is false.
// Errors are collected per chat so one bad chat cannot block the rest of the
// tick.
func (r *Runner) scanRepoChats(ctx context.Context) error {
	if !r.chatEnabled() {
		return nil
	}
	entries, err := os.ReadDir(r.repoChatsRoot())
	if errors.Is(err, fs.ErrNotExist) {
		return nil // no repo chats created yet
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		chatID := e.Name()
		if err := r.finalizeRepoChatRun(ctx, chatID); err != nil {
			errs = append(errs, fmt.Errorf("chat %s finalize: %w", chatID, err))
		}
		if err := r.dispatchRepoChat(ctx, chatID); err != nil {
			if isMirrorLag(err) {
				continue // wait for the mirror to catch up; retry next tick
			}
			errs = append(errs, fmt.Errorf("chat %s dispatch: %w", chatID, err))
		}
	}
	return errors.Join(errs...)
}

// finalizeRepoChatRun inspects a chat's lock: if the owner has exited, read the
// run's result and append the agent's final message to the thread, then
// release the lock and discard the clone. Missing state (no lock, no run) is a
// silent no-op so the sweep can run every tick without a per-chat predicate.
func (r *Runner) finalizeRepoChatRun(ctx context.Context, chatID string) error {
	info, ok, err := lock.Read(r.repoChatLockPath(chatID))
	if err != nil {
		return err
	}
	if !ok {
		return nil // no run has ever been dispatched here
	}
	runDir, hasRun, err := r.repoChatMeta(chatID).LatestRunDir()
	if err != nil {
		return err
	}
	jobLive := r.live(info)

	// Post the reply as early as it is safe to. A run whose output.json carries
	// an unambiguous terminal result — a stopReason (Success) or a clean error —
	// is done producing text, so the reply can be appended now even while the
	// worker Job still reads live because it is uploading its acpx session
	// snapshot (issue #1295). Appending only writes the private chat thread; it
	// touches neither the run dir, the Job nor the snapshot, so it is safe
	// before teardown. When the Job is already gone the outcome is final
	// regardless of terminal-ness (a crash leaves no stopReason), so post then
	// too. appendRepoChatReplyIfReady is idempotent, so the teardown pass below
	// (and any redundant finalize wake) never double-posts.
	if hasRun {
		if err := r.appendRepoChatReplyIfReady(ctx, chatID, runDir, info, jobLive); err != nil {
			return err
		}
	}
	if jobLive {
		return nil // reply may be posted; defer teardown until the worker exits
	}

	// A lock with no run directory is not a state dispatchRepoChat can produce
	// (it CreateRun()s before writing the lock, and teardown never deletes run
	// dirs), so this branch is defensive: tear down, but still tell the human
	// their turn produced nothing rather than dropping it silently. The reply
	// path above handles every reachable case.
	if !hasRun {
		if _, aerr := r.repoChatStore(chatID).Append(chatRoleSystem, "", repoChatFailureNote, r.now()); aerr != nil {
			return fmt.Errorf("append repo-chat reply: %w", aerr)
		}
	}

	// The owner is gone: tear the run down — release the lock, discard the
	// working tree, delete the dispatcher-side Job — and clear the replied
	// marker so the chat's next run starts fresh.
	_ = lock.Release(r.repoChatLockPath(chatID))
	if rerr := clone.Remove(r.repoChatCloneDir(chatID)); rerr != nil {
		slog.ErrorContext(ctx, "remove repo-chat clone failed",
			"component", "loop", "loop", r.Repo.Name, "chat", chatID, "err", rerr)
	}
	if info.Match != "" {
		if cerr := r.dispatcher().Cleanup(ctx, info); cerr != nil {
			slog.ErrorContext(ctx, "cleanup repo-chat worker failed",
				"component", "loop", "loop", r.Repo.Name, "chat", chatID, "err", cerr)
		}
	}
	_ = r.repoChatMeta(chatID).Delete(repoChatRepliedKey)
	return nil
}

// repoChatRepliedKey is the per-chat meta key recording the run directory whose
// reply has already been appended, so appendRepoChatReplyIfReady stays
// idempotent across the early (terminal-output) post and the later teardown
// pass. Cleared on teardown so the chat's next run is not mistaken for posted.
const repoChatRepliedKey = "chat-replied-run"

// appendRepoChatReplyIfReady posts the run's reply — or a classified failure
// note — to the chat thread when it is safe: either the output carries an
// unambiguous terminal result, or the worker Job is already gone (jobLive
// false) so the outcome is final. It is idempotent via repoChatRepliedKey: a
// second call for the same run (the teardown pass, or a redundant finalize
// wake) is a no-op, so the reply is posted exactly once (issue #1295).
func (r *Runner) appendRepoChatReplyIfReady(ctx context.Context, chatID, runDir string, info lock.Info, jobLive bool) error {
	res, rerr := agent.ReadResult(runDir)
	terminal := rerr == nil && (res.Success || res.ErrorMessage != "")
	if jobLive && !terminal {
		return nil // still streaming (or crashed but the Job has not exited) — wait
	}
	runKey := filepath.Base(runDir)
	st := r.repoChatMeta(chatID)

	if !jobLive {
		// Teardown pass: the caller releases the lock immediately after, so this
		// runs exactly once per run regardless of the marker. Post unless the
		// early pass already did — a Get error here treats the run as
		// not-yet-posted and posts, which is the safe bias at teardown (a
		// missing reply is worse than a rare duplicate).
		if prev, ok, gerr := st.Get(repoChatRepliedKey); gerr == nil && ok && prev == runKey {
			return nil // already posted by the early pass
		}
		return r.appendRepoChatReply(ctx, chatID, runDir, res, rerr, info, jobLive)
	}

	// Early pass: the Job is still uploading its snapshot, so this can run on
	// every tick until the Job exits and MUST be idempotent — the marker is the
	// only dedup state. Reserve the marker BEFORE posting; if it cannot be read
	// or written, do not risk a per-tick repost — leave the reply for the
	// teardown pass, which posts exactly once (issue #1295).
	if prev, ok, gerr := st.Get(repoChatRepliedKey); gerr != nil {
		return nil // marker unreadable: defer to the once-only teardown pass
	} else if ok && prev == runKey {
		return nil // already posted for this run
	}
	if serr := st.Set(repoChatRepliedKey, runKey); serr != nil {
		slog.ErrorContext(ctx, "reserve repo-chat reply marker failed",
			"component", "loop", "loop", r.Repo.Name, "chat", chatID, "err", serr)
		return nil // cannot reserve the idempotency slot: defer to teardown
	}
	if err := r.appendRepoChatReply(ctx, chatID, runDir, res, rerr, info, jobLive); err != nil {
		// Release the reserved slot so the next tick (or teardown) retries
		// cleanly instead of skipping on a marker that guards no message.
		_ = st.Delete(repoChatRepliedKey)
		return err
	}
	return nil
}

// appendRepoChatReply posts one reply (or classified failure note) to the chat
// thread from a parsed run result. It carries no idempotency of its own — the
// caller (appendRepoChatReplyIfReady) owns the replied marker — so the two
// call sites (early pass, teardown pass) share one body.
func (r *Runner) appendRepoChatReply(ctx context.Context, chatID, runDir string, res agent.Result, rerr error, info lock.Info, jobLive bool) error {
	text, leaked := "", ""
	if rerr == nil && res.Success {
		text = strings.TrimSpace(res.Text)
		// A reply that is raw tool-call framing is not an answer (issue #1413).
		// Blank it so the system-note branch below fires: appending it verbatim
		// would look like a reply and leave the human reading markup.
		if leaked = leakedToolMarkup(text); leaked != "" {
			slog.ErrorContext(ctx, "repo chat: reply rejected",
				"component", "loop", "loop", r.Repo.Name, "chat", chatID,
				"reason", leakedMarkupReason(leaked))
			text = ""
		}
	}
	role, body := chatRoleAgent, text
	if text == "" {
		// The run failed or produced nothing usable. Log the cause and record a
		// system note so the message is not silently dropped; the note names the
		// cause when we recognise it so the human knows whether a resend can help
		// (#1290, #1280).
		role, body = chatRoleSystem, r.repoChatFailureBody(ctx, chatID, runDir, res, rerr, info, jobLive, leaked)
	}
	if _, aerr := r.repoChatStore(chatID).Append(role, "", body, r.now()); aerr != nil {
		return fmt.Errorf("append repo-chat reply: %w", aerr)
	}
	slog.InfoContext(ctx, "repo chat: appended agent reply",
		"component", "loop", "loop", r.Repo.Name, "chat", chatID, "role", role)
	return nil
}

// repoChatFailureBody classifies a repo-chat run that produced no usable reply,
// logs the cause the way the per-issue lane does (a structured "repo chat: run
// failed" line carrying the classified reason and a stderr/err tail), persists
// the same on-disk diagnostics the issue lane writes, and returns the system
// note to append. Before #1280 every failed run logged nothing and appended a
// fixed note, so three different underlying failures — a runstore keyspace
// rejection, a mid-run credential roll and a fleet-wide auth expiry — all looked
// identical and each cost a long diagnosis (exec-ing the ephemeral worker Pod or
// reading stderr on the PVC).
//
// info/jobLive gate the Pod-level work: the dispatcher's Classify and
// Diagnostics only have a terminal Pod state to read once the worker Job is gone
// (jobLive false) and only when the run reached a real worker (info.Match set),
// so on the early terminal-output pass — a clean agent error while the Job is
// still uploading its snapshot — the log carries the agent-side result alone.
//
// leaked is the control token the caller's rejection detector matched, or "" when
// the reply was not rejected for leaked markup.
func (r *Runner) repoChatFailureBody(ctx context.Context, chatID, runDir string, res agent.Result, rerr error, info lock.Info, jobLive bool, leaked string) string {
	// A rejected reply is not a failed run: the agent succeeded, it just emitted
	// its tool-call framing as prose (issue #1413). Name that, so the human
	// waiting for an answer sees "rejected as malformed" rather than the neutral
	// "produced no reply" note — which reads as if the agent had nothing to say.
	// Checked before the success short-circuit below, which such a run would
	// otherwise take.
	if leaked != "" {
		return fmt.Sprintf(repoChatMalformedNoteFmt, leaked)
	}
	// A run that succeeded but produced an empty reply is a benign "no answer",
	// not a failure: keep the neutral note and do not raise an error-level log.
	if rerr == nil && res.Success {
		return repoChatFailureNote
	}

	// Ask the dispatcher how the worker died — the same Pod-level diagnosis the
	// per-issue lane runs (classifyRunFailure), which surfaces an infra start
	// failure the agent-side Result cannot show. Best effort: a classify error
	// must not change the outcome, only the richness of the log.
	var sf agent.StartFailure
	classified := false
	if !jobLive && info.Match != "" {
		s, ok, cerr := r.dispatcher().Classify(ctx, info)
		if cerr != nil {
			slog.ErrorContext(ctx, "repo chat: classify run failed",
				"component", "loop", "loop", r.Repo.Name, "chat", chatID, "err", cerr)
		} else {
			sf, classified = s, ok
		}
	}

	stderr, _ := stderrTailText(runDir)
	authMsg, isAuth := authFailure(res, runDir)

	// The daemon-log line #1280 asks for: the classified cause plus a stderr/err
	// tail, so an operator sees why a chat turn failed without exec-ing the
	// ephemeral worker Pod or reading the run's stderr on the PVC.
	slog.ErrorContext(ctx, "repo chat: run failed",
		"component", "loop", "loop", r.Repo.Name, "chat", chatID,
		"classified", classified, "reason", firstNonEmpty(sf.Reason, res.ErrorKind),
		"agentStarted", sf.AgentStarted, "timeout", sf.Timeout, "auth", isAuth,
		"err", firstNonEmpty(authMsg, res.ErrorMessage, sf.Message, stderrLastLine(stderr)))

	// Persist the same on-disk diagnostics the issue lane writes (issue #671) so
	// the AgentLoop per-run view shows the cause without exec-ing the PVC.
	if !jobLive && info.Match != "" {
		writeWorkerDiagnostics(ctx, runDir, r.dispatcher(), info)
		writeStartFailure(runDir, sf, agent.KindChat, r.now())
	}

	// Auth wins any tie (an expired credential that killed the agent also looks
	// like a crash, and the auth advice is the one that helps — #733, #1290).
	// An infra start failure leaves no agent-side result for repoChatFailureText
	// to name, so surface it from the classifier here.
	switch {
	case isAuth:
		return repoChatAuthNote
	case classified && !sf.AgentStarted:
		return repoChatInfraNote
	default:
		return repoChatFailureText(runDir, true)
	}
}

// firstNonEmpty returns the first argument that is not the empty string, or ""
// when every argument is empty. It picks the most specific failure detail
// available for a log field without a nested chain of if-guards.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// stderrLastLine returns the last non-blank line of s, trimmed, or "" when s is
// blank. The tail's final line is where a preflight rejection or an EOF from a
// mid-run daemon roll lands, so it is the single most useful line to carry in
// the "repo chat: run failed" log when there is no cleaner result to quote.
func stderrLastLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if t := strings.TrimSpace(lines[i]); t != "" {
			return t
		}
	}
	return ""
}

// dispatchRepoChat starts a read-only agent run for a chat that has an
// unanswered human message and no run in flight. It mirrors the per-issue
// chat's crash-safety contract: deliveredSeq is advanced only after the
// dispatch + lock write succeed, so a crash in between re-includes the same
// messages next tick rather than dropping them.
func (r *Runner) dispatchRepoChat(ctx context.Context, chatID string) error {
	cs := r.repoChatStore(chatID)
	th, msgs, err := cs.Load()
	if err != nil {
		return err
	}
	if len(msgs) == 0 || msgs[len(msgs)-1].Seq <= th.DeliveredSeq {
		return nil // nothing new since the last delivery
	}
	// Only a pending user message steers a run. An agent- or system-only tail
	// (a reply we just appended) has nothing to answer.
	if !hasPendingUserMessage(msgs, th.DeliveredSeq) {
		return nil
	}
	if _, live, err := r.isHeldLive(r.repoChatLockPath(chatID)); err != nil {
		return err
	} else if live {
		return nil // a run is in flight; this message folds into its next turn
	}

	// A working clone lets the agent read the code to answer.
	if err := r.ensureRepoChatClone(ctx, chatID); err != nil {
		return err
	}
	if r.HelperCmd != "" {
		if err := gitcred.Install(ctx, r.repoChatCloneDir(chatID), r.workerHelper()); err != nil {
			return err
		}
	}
	if err := clone.ActivatePreCommit(ctx, r.repoChatCloneDir(chatID)); err != nil {
		return err
	}

	runDir, err := r.repoChatMeta(chatID).CreateRun(r.now())
	if err != nil {
		return err
	}
	promptText, tip := buildRepoChatPrompt(r.Repo.Name, th, msgs)
	// The chat user may not be on the forge allowlist, but they are the one
	// giving this run its task (issue #1604).
	promptText += agent.TrustNote(r.Repo.Config.AllowedAuthors(), "the human in this chat")
	promptPath, err := agent.WritePrompt(runDir, promptText)
	if err != nil {
		return err
	}
	// acpx runs with its cwd set to the clone, so pass an absolute prompt path.
	promptPath, err = filepath.Abs(promptPath)
	if err != nil {
		return err
	}

	issue := agent.Issue{
		Number: repoChatKey(chatID),
		Title:  "Repo chat " + chatID,
		URL:    r.repoChatURL(chatID),
	}
	session := r.repoChatSession(chatID)
	info, err := r.dispatch(ctx, issue, agent.StartSpec{
		Bin:        r.Bin,
		Config:     r.acpxFor(ctx, nil, forges.Issue{}),
		CloneDir:   r.repoChatCloneDir(chatID),
		Session:    session,
		PromptPath: promptPath,
		OutputPath: filepath.Join(runDir, agent.OutputFile),
		StderrPath: filepath.Join(runDir, agent.StderrFile),
		// A repo chat has no label lane; hide it from Adopt (issue #852).
		Kind: agent.KindChat,
	})
	if err != nil {
		return err
	}
	r.stats.started++
	if err := lock.Write(r.repoChatLockPath(chatID), info); err != nil {
		return err
	}
	// Advance the delivered mark only now that the dispatch + lock write have
	// both succeeded (issue #851). A duplicated user message is harmless; a
	// dropped one is not.
	if tip > 0 {
		if err := cs.AdvanceDelivered(tip); err != nil {
			slog.ErrorContext(ctx, "advance repo-chat delivered failed",
				"component", "loop", "loop", r.Repo.Name, "chat", chatID, "err", err)
		}
	}
	slog.InfoContext(ctx, "repo chat: dispatched agent run",
		"component", "loop", "loop", r.Repo.Name, "chat", chatID, "session", session)
	return nil
}

// ensureRepoChatClone materialises the chat's working tree on headBranch,
// seeded from the shared per-loop clone cache (the same mechanism ensureClone
// uses for issues).
func (r *Runner) ensureRepoChatClone(ctx context.Context, chatID string) error {
	if err := r.ensureCloneCache(ctx); err != nil {
		return err
	}
	return clone.SeedFromCache(ctx, r.Repo.Config.RepoURL, r.Repo.Config.HeadBranch,
		r.cloneCacheDir(), r.repoChatCloneDir(chatID), r.HelperCmd)
}

// buildRepoChatPrompt renders the read-only system instructions plus the
// undelivered conversation tail into the run prompt. The second return value
// is the seq of the tip message; callers pass it to AdvanceDelivered after the
// dispatch + lock write succeed. A small context tail beyond the undelivered
// messages is included so the agent recalls what it previously answered.
func buildRepoChatPrompt(repo string, th chatThread, msgs []chatMessage) (string, int) {
	tip := msgs[len(msgs)-1].Seq
	const contextTail = 10
	start := 0
	if len(msgs) > contextTail {
		start = len(msgs) - contextTail
	}
	// Ensure every undelivered message is included even if it precedes the tail.
	for i, m := range msgs {
		if m.Seq > th.DeliveredSeq && i < start {
			start = i
			break
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b,
		"You are AgentLoop's repository chat assistant for the `%s` repository. "+
			"A human is chatting with you privately in the AgentLoop UI. This "+
			"conversation is NOT attached to any tracker issue.\n\n"+
			"Your job is to answer their questions about this repository. The full "+
			"repository is checked out in your working directory — read whatever "+
			"files you need to give an accurate, specific answer, citing file paths "+
			"where it helps.\n\n"+
			"This is a READ-ONLY conversation:\n"+
			"- Do NOT push commits, create branches, or open pull requests.\n"+
			"- Do NOT edit issues, comments or labels on the forge.\n"+
			"- Produce a single Markdown reply suitable for display in a chat "+
			"thread; it is posted back to the human verbatim.\n\n"+
			"## Conversation\n\n",
		repo)
	for _, m := range msgs[start:] {
		who := "system"
		switch m.Role {
		case chatRoleUser:
			if m.Author != "" {
				who = fmt.Sprintf("the human (@%s)", m.Author)
			} else {
				who = "the human"
			}
		case chatRoleAgent:
			who = "you (agent)"
		}
		fresh := ""
		if m.Seq > th.DeliveredSeq {
			fresh = " · **new**"
		}
		fmt.Fprintf(&b, "**%s** (%s%s):\n\n%s\n\n",
			who, m.Time.Format("2006-01-02 15:04 MST"), fresh, strings.TrimSpace(m.Text))
	}
	return b.String(), tip
}
