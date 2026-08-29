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
	"hash/fnv"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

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

// repoChatFailureNote is appended to the thread as a system message when a run
// produced no usable reply, so the human learns their message was not answered
// instead of watching it vanish silently.
const repoChatFailureNote = "The agent run did not produce a reply. Please send your message again to retry."

// repoChatKey derives a stable, positive synthetic issue number from a chat id
// (see repoChatKeyBase). It is used only as agent.Issue.Number.
func repoChatKey(chatID string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(chatID))
	return repoChatKeyBase + int(h.Sum32()%100_000_000)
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
	if r.live(info) {
		return nil // agent still running
	}
	// The owner is gone. Whatever the outcome, tear the run down: release the
	// lock, discard the working tree, delete the dispatcher-side Job.
	release := func() {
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
	}
	defer release()

	runDir, hasRun, err := r.repoChatMeta(chatID).LatestRunDir()
	if err != nil {
		return err
	}
	text := ""
	if hasRun {
		if res, rerr := agent.ReadResult(runDir); rerr == nil && res.Success {
			text = strings.TrimSpace(res.Text)
		}
	}
	role, body := chatRoleAgent, text
	if text == "" {
		// The run failed or produced nothing usable. Record a system note so
		// the message is not silently dropped; the human can resend to retry.
		role, body = chatRoleSystem, repoChatFailureNote
	}
	if _, aerr := r.repoChatStore(chatID).Append(role, "", body, r.now()); aerr != nil {
		return fmt.Errorf("append repo-chat reply: %w", aerr)
	}
	slog.InfoContext(ctx, "repo chat: appended agent reply",
		"component", "loop", "loop", r.Repo.Name, "chat", chatID, "role", role)
	return nil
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
		Config:     r.acpxFor(ctx, forges.Issue{}),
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
