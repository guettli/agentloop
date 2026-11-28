package loop

// Chat-flow glue between the label state machine (finishOne / start) and the
// per-issue chat store. See internal/loop/chat.go for the on-disk layout.
// Issue #851.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strings"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/tracker"
)

// chatEnabled reports whether the loop's Chat config is turned on.
func (r *Runner) chatEnabled() bool {
	return r.Repo.Config.Chat.Enabled
}

// parkForChat handles the "agent asked a question, wait for the human" route.
// The lock is released, the agent's final text is appended to the private
// chat thread, a one-line ping comment is posted so a mobile notification
// lands, and the issue is moved to the parking label. cleanup() is
// deliberately NOT called: promptKey and sessionKey must survive so
// resumeParkedChats can restore the InputLabel and re-dispatch against the
// same acpx session.
func (r *Runner) parkForChat(ctx context.Context, p *config.Prompt, issue forges.Issue, target, text string) error {
	_ = lock.Release(r.lockPath(issue.Number))
	if strings.TrimSpace(text) != "" {
		if _, err := r.chatStoreFor(issue.Number).Append(chatRoleAgent, "", text, r.now()); err != nil {
			return fmt.Errorf("append agent chat message: %w", err)
		}
	}
	if err := r.postChatPing(ctx, issue); err != nil {
		return fmt.Errorf("post chat ping: %w", err)
	}
	if err := r.moveLoopLabel(ctx, p, issue, target); err != nil {
		return err
	}
	// Partial cleanup, holdForCI-style: drop the per-attempt counters (the
	// agent finished its turn — a fresh crash-signature or restart counter
	// must not carry into the resume) and prune old runs to bound disk.
	// Keep promptKey, sessionKey, the snapshot and the clone so
	// resumeParkedChats' redispatch inherits the same acpx session and
	// working tree.
	st := r.store(issue.Number)
	_ = st.Delete(restartsKey)
	_ = st.Delete(crashSignatureKey)
	_ = st.Delete(sameCrashStreakKey)
	if err := st.PruneRuns(r.Repo.Config.RateLimitWindow+cleanupRunMargin, cleanupKeepRuns, r.now()); err != nil {
		slog.ErrorContext(ctx, "prune runs failed", "component", "loop", "issue", issue.Number, "err", err)
	}
	r.stats.finishedOK++
	r.refreshAndSummarize(ctx, issue.Number)
	return nil
}

// postChatPing posts a one-line public comment nudging the issue's most
// recent human actor to open the AgentLoop UI and answer. The content of
// the question stays private in the chat thread — this comment carries
// only the mention + a link, so GitHub's own @-notification does the
// "phone lights up" job without leaking the question itself.
func (r *Runner) postChatPing(ctx context.Context, issue forges.Issue) error {
	login := r.resolveChatPingMention(ctx, issue)
	link := fmt.Sprintf("%s/issues/%s/%d/chat", uiLinkBaseURL, r.Repo.Name, issue.Number)
	var body string
	if login != "" {
		body = fmt.Sprintf(
			"%s 🤔 @%s I have a question — please answer in the AgentLoop UI: %s\n\n"+
				"_(This comment is only a notification; the question itself is in the private chat thread.)_",
			agentloopCommentPrefix, login, link)
	} else {
		body = fmt.Sprintf(
			"%s 🤔 I have a question — please answer in the AgentLoop UI: %s\n\n"+
				"_(This comment is only a notification; the question itself is in the private chat thread.)_",
			agentloopCommentPrefix, link)
	}
	return r.Tracker.CreateComment(ctx, issue.Number, body)
}

// resolveChatPingMention picks the person most likely to see and act on
// the chat ping: the last non-bot human who commented on the issue,
// falling back to the issue's author. Bot logins (Config.BotUsernames and
// BotUsername) are skipped so the ping never tags a CI bot or the loop's
// own reply account, and so is anyone not on the allowlist (#1596). Returns
// "" when nothing resolves — the caller then posts the ping without an
// @mention rather than tagging the whole allowlist.
func (r *Runner) resolveChatPingMention(ctx context.Context, issue forges.Issue) string {
	bots := map[string]bool{}
	for _, b := range r.Repo.Config.BotUsernames {
		bots[strings.ToLower(b)] = true
	}
	if b := strings.TrimSpace(r.Repo.Config.BotUsername); b != "" {
		bots[strings.ToLower(b)] = true
	}
	// Only a human on the allowlist (Usernames) is pinged: tagging a
	// stranger who commented on the issue would invite them into the chat
	// (#1596).
	pingable := func(login string) bool {
		return login != "" && !bots[strings.ToLower(login)] && r.loginAllowed(login)
	}
	comments, err := r.Tracker.ListIssueComments(ctx, issue.Number)
	if err != nil {
		if limited, _, _ := tracker.IsRateLimitDetail(err); !limited {
			slog.WarnContext(ctx, "resolve chat ping mention: list comments failed",
				"component", "loop", "issue", issue.Number, "err", err)
		}
		comments = nil
	}
	for i := len(comments) - 1; i >= 0; i-- {
		login := strings.TrimSpace(comments[i].Author.Login)
		if !pingable(login) {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(comments[i].Body), agentloopCommentPrefix) {
			continue // agentloop's own bot notes are not evidence of a watching human
		}
		return login
	}
	if a := strings.TrimSpace(issue.Author.Login); pingable(a) {
		return a
	}
	return ""
}

// resumeParkedChats visits every meta dir with a chat thread whose tip is
// beyond deliveredSeq and restores the InputLabel of the parked prompt so
// start() re-dispatches against the same acpx session on the same tick.
// A live agent lock defers the resume; an escalated issue (NeedSupervisor)
// is left alone.
func (r *Runner) resumeParkedChats(ctx context.Context) error {
	if !r.chatEnabled() {
		return nil
	}
	entries, err := os.ReadDir(r.IssuesDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		n, ok := metaDirNumber(e.Name())
		if !ok {
			continue
		}
		if err := r.resumeOneChat(ctx, n); err != nil {
			if limited, _, _ := tracker.IsRateLimitDetail(err); limited {
				r.noteForgeRateLimit("chat", n, "resume parked chats", r.now(), tracker.RateLimitUnknown)
				return nil
			}
			errs = append(errs, fmt.Errorf("issue %d: %w", n, err))
		}
	}
	return errors.Join(errs...)
}

// resumeOneChat is the per-issue body of resumeParkedChats, split out so
// tests can drive it directly.
func (r *Runner) resumeOneChat(ctx context.Context, n int) error {
	// A developer has taken the issue over (#1516 B3): leave it alone until
	// they hand it back.
	if r.devHeld(n) {
		return nil
	}
	cs := r.chatStoreFor(n)
	th, msgs, err := cs.Load()
	if err != nil {
		return fmt.Errorf("load chat: %w", err)
	}
	if len(msgs) == 0 || msgs[len(msgs)-1].Seq <= th.DeliveredSeq {
		return nil
	}
	// Only user messages steer the label state machine. An agent- or
	// system-only tail (e.g. the parking append + a "run interrupted"
	// system line) has nothing pending; nudging the label would just
	// churn the issue with no new instruction to answer.
	if !hasPendingUserMessage(msgs, th.DeliveredSeq) {
		return nil
	}
	if _, live, err := r.isHeldLive(r.lockPath(n)); err != nil {
		return fmt.Errorf("check lock: %w", err)
	} else if live {
		return nil // mid-run: the message will be folded into the next prompt
	}
	promptName, ok, err := r.store(n).Get(promptKey)
	if err != nil {
		return fmt.Errorf("read prompt key: %w", err)
	}
	if !ok || strings.TrimSpace(promptName) == "" {
		return nil // no parked prompt recorded — the chat has messages but no target
	}
	p, ok := r.promptByName(promptName)
	if !ok {
		return nil // prompt was removed from config since parking
	}
	issue, err := r.Tracker.GetIssue(ctx, n)
	if errors.Is(err, forges.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if hasLabel(issue, SupervisorLabel) {
		return nil // escalated: a human is already on the hook
	}
	if hasLabel(issue, p.InputLabel) || hasLabel(issue, p.InProcessLabel) {
		return nil // already queued or running; leave it alone
	}
	// deliveredSeq is deliberately NOT bumped here: the advance happens
	// after the resumed run's dispatch + lock write succeed (startOne),
	// so a crash between now and the next tick re-includes the messages
	// rather than dropping them.
	if err := r.moveLoopLabel(ctx, p, issue, p.InputLabel); err != nil {
		return err
	}
	slog.InfoContext(ctx, "chat: restored input label for parked issue",
		"component", "loop", "loop", r.Repo.Name, "issue", n, "prompt", p.Name, "label", p.InputLabel)
	return nil
}

// hasPendingUserMessage reports whether the message log contains a user
// message with seq > deliveredSeq. Used by resumeOneChat to distinguish an
// undelivered agent- or system-message tail (nothing to answer) from a
// fresh human reply (restart the label lane).
func hasPendingUserMessage(msgs []chatMessage, deliveredSeq int) bool {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Seq <= deliveredSeq {
			return false
		}
		if msgs[i].Role == chatRoleUser {
			return true
		}
	}
	return false
}

// buildChatSection renders the undelivered chat context (thread tail
// beyond deliveredSeq) as a markdown block ready to append to the run
// prompt. The second return value is the seq of the last-included
// message; callers pass it to AdvanceDelivered after the dispatch + lock
// write succeed so a crash between prompt-write and dispatch re-includes
// the same messages on the next tick. Returns "" and 0 when there is
// nothing to include.
func (r *Runner) buildChatSection(n int) (string, int, error) {
	th, msgs, err := r.chatStoreFor(n).Load()
	if err != nil {
		return "", 0, err
	}
	if len(msgs) == 0 {
		return "", 0, nil
	}
	tip := msgs[len(msgs)-1].Seq
	if tip <= th.DeliveredSeq {
		return "", 0, nil
	}
	// Include a small tail beyond the undelivered messages so the agent
	// has recall of what it asked and what the human previously answered
	// — otherwise the resumed agent sees only the newest user line with
	// no idea what it is a reply to. Cap at the last N messages to keep
	// the prompt bounded on a long-running chat.
	const contextTail = 10
	start := 0
	if len(msgs) > contextTail {
		start = len(msgs) - contextTail
	}
	// Ensure every undelivered message is included even if contextTail
	// is smaller than the undelivered slice.
	for i, m := range msgs {
		if m.Seq > th.DeliveredSeq && i < start {
			start = i
			break
		}
	}
	var b strings.Builder
	b.WriteString("\n\n---\n\n## Chat context\n\n")
	b.WriteString("The AgentLoop UI carries a private chat thread for this issue. ")
	b.WriteString("Messages tagged **you** are the human's replies to your questions; ")
	b.WriteString("messages tagged **agent** are your previous questions. ")
	b.WriteString("Answer the pending question(s) below, then either finish the run ")
	b.WriteString("(routes to the prompt's output label) or emit `<!-- loop-route: ")
	b.WriteString(r.Repo.Config.Chat.QuestionRoute)
	b.WriteString(" -->` again with your next question.\n\n")
	for _, m := range msgs[start:] {
		who := "system"
		switch m.Role {
		case chatRoleUser:
			if m.Author != "" {
				who = fmt.Sprintf("you (@%s)", m.Author)
			} else {
				who = "you"
			}
		case chatRoleAgent:
			who = "agent"
		}
		fresh := ""
		if m.Seq > th.DeliveredSeq {
			fresh = " · **new**"
		}
		fmt.Fprintf(&b, "**%s** (%s%s):\n\n%s\n\n",
			who, m.Time.Format("2006-01-02 15:04 MST"), fresh, strings.TrimSpace(m.Text))
	}
	return b.String(), tip, nil
}
