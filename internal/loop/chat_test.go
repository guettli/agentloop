package loop

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
)

// enableChat turns the feature on for the runner and wires the per-prompt
// "question" route so finishOne resolves it to waitLabel.
func enableChat(r *Runner, waitLabel string) {
	r.Repo.Config.Chat.Enabled = true
	r.Repo.Config.Chat.QuestionRoute = config.DefaultChatQuestionRoute
	r.Repo.Config.Chat.Retention = config.DefaultChatRetention
	for _, p := range r.Repo.Prompts {
		if p.Routes == nil {
			p.Routes = map[string]string{}
		}
		p.Routes[config.DefaultChatQuestionRoute] = waitLabel
	}
}

// writeQuestionRunOutput writes an acpx-shaped output.json into runDir that
// finishOne parses as "agent succeeded and emitted route with `text` as its
// final message".
func writeQuestionRunOutput(t *testing.T, runDir, text, route string) {
	t.Helper()
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"` + text + `\n\n<!-- loop-route: ` + route + ` -->"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestChatParkOnQuestionRoute proves that a run emitting the configured
// question route parks the issue on the waiting label, appends the text to
// the private chat thread (not a public comment), posts exactly one ping,
// and preserves promptKey + sessionKey for the resume flow.
func TestChatParkOnQuestionRoute(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	enableChat(r, "loop/plan-waiting")

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}
	writeQuestionRunOutput(t, runDir, "What database should I use?", config.DefaultChatQuestionRoute)

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-waiting") {
		t.Fatalf("issue must be parked on loop/plan-waiting; got %v", got)
	}
	if contains(got, "loop/plan-done") || contains(got, "loop/plan-in-process") {
		t.Fatalf("labels %v; must not carry plan-done or plan-in-process after chat park", got)
	}

	_, msgs, err := r.chatStoreFor(1).Load()
	if err != nil {
		t.Fatalf("chat load: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Role != chatRoleAgent {
		t.Fatalf("chat messages = %v; want exactly one agent message", msgs)
	}
	if !strings.Contains(msgs[0].Text, "What database should I use?") {
		t.Fatalf("agent message text = %q; want the question body", msgs[0].Text)
	}
	if n := len(f.comments[1]); n != 1 {
		t.Fatalf("issue comments = %d; want exactly one ping", n)
	}
	if !strings.Contains(f.comments[1][0], "AgentLoop UI") {
		t.Fatalf("ping comment = %q; must mention AgentLoop UI", f.comments[1][0])
	}
	if v, ok, _ := r.store(1).Get(promptKey); !ok || v != "plan" {
		t.Fatalf("promptKey after park = (%q, %v); must be preserved", v, ok)
	}
	if v, ok, _ := r.store(1).Get(sessionKey); !ok || v == "" {
		t.Fatalf("sessionKey after park = (%q, %v); must survive park", v, ok)
	}
	// sessionGen must NOT be bumped by a chat park.
	if v, ok, _ := r.store(1).Get(sessionGenKey); ok {
		t.Fatalf("sessionGenKey should be absent after park; got %q", v)
	}
}

// TestChatResumeRestoresInputLabel proves that a user reply on a parked
// issue restores the InputLabel and the next tick re-dispatches on the same
// acpx session with the reply folded into the prompt.
func TestChatResumeRestoresInputLabel(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-waiting")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	enableChat(r, "loop/plan-waiting")

	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.chatStoreFor(1).Append(chatRoleAgent, "", "Original question", now()); err != nil {
		t.Fatal(err)
	}
	if err := r.chatStoreFor(1).AdvanceDelivered(1); err != nil {
		t.Fatal(err)
	}
	if _, err := r.chatStoreFor(1).Append(chatRoleUser, "guettli", "Use postgres.", now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Chat resume runs before the per-prompt loop, so start() dispatches
	// on the same tick: the final label is loop/plan-in-process.
	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-in-process") {
		t.Fatalf("issue should be re-dispatched to loop/plan-in-process; got %v", got)
	}
	if contains(got, "loop/plan-waiting") {
		t.Fatalf("labels %v; waiting label should be gone after resume", got)
	}

	th, msgs, err := r.chatStoreFor(1).Load()
	if err != nil {
		t.Fatalf("chat load: %v", err)
	}
	if th.DeliveredSeq < 2 {
		t.Fatalf("deliveredSeq = %d; want >= 2 after resume dispatch", th.DeliveredSeq)
	}
	if len(msgs) != 2 {
		t.Fatalf("messages = %d; want 2 (question + reply)", len(msgs))
	}

	runDir, ok, err := r.store(1).LatestRunDir()
	if !ok || err != nil {
		t.Fatalf("LatestRunDir = (%s, %v, %v)", runDir, ok, err)
	}
	promptBytes, err := os.ReadFile(filepath.Join(runDir, "prompt.md"))
	if err != nil {
		t.Fatalf("read prompt.md: %v", err)
	}
	prompt := string(promptBytes)
	if !strings.Contains(prompt, "## Chat context") {
		t.Fatalf("prompt.md missing chat section; body starts:\n%s", prompt[:min(400, len(prompt))])
	}
	if !strings.Contains(prompt, "Use postgres.") {
		t.Fatalf("prompt.md missing human reply text:\n%s", prompt[:min(400, len(prompt))])
	}
	// The trust note is the final section, after every appended one (#1604).
	if i := strings.LastIndex(prompt, "## Untrusted input"); i < strings.LastIndex(prompt, "## Chat context") {
		t.Fatalf("trust note missing or not last:\n%s", prompt)
	}
}

// TestChatDisabledFallsThrough proves that when Chat.Enabled is false the
// question route acts as a normal route: the text becomes a public comment
// and the chat thread stays empty.
func TestChatDisabledFallsThrough(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	planP := planPrompt()
	planP.Routes = map[string]string{config.DefaultChatQuestionRoute: "loop/plan-waiting"}
	r.Repo.Prompts = []*config.Prompt{planP}

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	writeQuestionRunOutput(t, runDir, "Which framework?", config.DefaultChatQuestionRoute)

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	_, msgs, err := r.chatStoreFor(1).Load()
	if err != nil {
		t.Fatalf("chat load: %v", err)
	}
	if len(msgs) != 0 {
		t.Fatalf("chat messages with feature disabled = %d; want 0", len(msgs))
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan-waiting") {
		t.Fatalf("labels = %v; want loop/plan-waiting after normal route", got)
	}
	if n := len(f.comments[1]); n < 1 {
		t.Fatalf("expected at least one public comment; got %d", n)
	}
}

// TestChatEnsuresRouteLabels proves EnsureLabels visits every route target
// so the chat parking label always exists on the forge.
func TestChatEnsuresRouteLabels(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	enableChat(r, "loop/plan-waiting")

	if err := r.ensureLabels(context.Background()); err != nil {
		t.Fatalf("ensureLabels: %v", err)
	}
	if !f.ensured["loop/plan-waiting"] {
		t.Fatalf("EnsureLabels should ensure route target loop/plan-waiting; ensured = %v", f.ensured)
	}
}

// TestChatAppendAdvance is a direct unit-level check for the store's core
// invariant: MaxSeq / DeliveredSeq / Load change predictably.
func TestChatAppendAdvance(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cs := newChatStore(dir)
	if tip, err := cs.MaxSeq(); err != nil || tip != 0 {
		t.Fatalf("empty MaxSeq = (%d, %v)", tip, err)
	}
	if _, err := cs.Append(chatRoleAgent, "", "Q?", now()); err != nil {
		t.Fatalf("append: %v", err)
	}
	if tip, _ := cs.MaxSeq(); tip != 1 {
		t.Fatalf("after 1st append MaxSeq = %d; want 1", tip)
	}
	if _, err := cs.Append(chatRoleUser, "u", "A.", now().Add(time.Second)); err != nil {
		t.Fatalf("append: %v", err)
	}
	if tip, _ := cs.MaxSeq(); tip != 2 {
		t.Fatalf("after 2nd append MaxSeq = %d; want 2", tip)
	}
	if err := cs.AdvanceDelivered(2); err != nil {
		t.Fatalf("advance: %v", err)
	}
	th, msgs, err := cs.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if th.DeliveredSeq != 2 {
		t.Fatalf("DeliveredSeq = %d; want 2", th.DeliveredSeq)
	}
	if len(msgs) != 2 || msgs[0].Seq != 1 || msgs[1].Seq != 2 {
		t.Fatalf("messages = %+v; want seq [1,2]", msgs)
	}
	// AdvanceDelivered must never regress the mark.
	if err := cs.AdvanceDelivered(1); err != nil {
		t.Fatalf("advance backwards: %v", err)
	}
	if th, _, _ := cs.Load(); th.DeliveredSeq != 2 {
		t.Fatalf("DeliveredSeq regressed to %d", th.DeliveredSeq)
	}
}

// TestChatPingResolvesLastCommenter proves mention-resolution picks the
// most recent non-bot human commenter and falls back to the issue author.
func TestChatPingResolvesLastCommenter(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open")
	f.authoredComments[1] = []forges.Comment{
		{ID: 10, Author: forges.User{Login: "alice"}, Body: "hello"},
		{ID: 11, Author: forges.User{Login: "github-actions[bot]"}, Body: "bot noise"},
		{ID: 12, Author: forges.User{Login: "loopbot"}, Body: agentloopCommentPrefix + " self post"},
	}
	r := newRunner(t, f, "")
	r.Repo.Config.BotUsernames = []string{"github-actions[bot]"}
	r.Repo.Config.BotUsername = "loopbot"
	r.Repo.Config.Usernames = []string{"guettli", "alice"}

	if got := r.resolveChatPingMention(context.Background(), *f.issues[1]); got != "alice" {
		t.Fatalf("resolveChatPingMention = %q; want alice", got)
	}
	// No comments: fall back to the issue author.
	f.authoredComments[1] = nil
	if got := r.resolveChatPingMention(context.Background(), *f.issues[1]); got != "guettli" {
		t.Fatalf("fallback = %q; want guettli", got)
	}
	// Bot author: no mention at all.
	f.issues[1].Author = forges.User{Login: "loopbot"}
	if got := r.resolveChatPingMention(context.Background(), *f.issues[1]); got != "" {
		t.Fatalf("bot-author = %q; want empty", got)
	}
}

// TestChatPingSkipsNonAllowlisted proves the chat ping never @-mentions a
// login outside the allowlist (#1596): a stranger's later comment is skipped
// in favour of an allowlisted commenter, and a stranger issue author is not
// used as the fallback.
func TestChatPingSkipsNonAllowlisted(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open")
	f.authoredComments[1] = []forges.Comment{
		{ID: 10, Author: forges.User{Login: "Alice"}, Body: "hello"},
		{ID: 11, Author: forges.User{Login: "stranger"}, Body: "me too"},
	}
	r := newRunner(t, f, "")
	r.Repo.Config.Usernames = []string{"guettli", "alice"}

	if got := r.resolveChatPingMention(context.Background(), *f.issues[1]); got != "Alice" {
		t.Fatalf("resolveChatPingMention = %q; want Alice (stranger skipped)", got)
	}
	f.authoredComments[1] = []forges.Comment{
		{ID: 11, Author: forges.User{Login: "stranger"}, Body: "me too"},
	}
	f.issues[1].Author = forges.User{Login: "outsider"}
	if got := r.resolveChatPingMention(context.Background(), *f.issues[1]); got != "" {
		t.Fatalf("stranger-only thread = %q; want empty", got)
	}
}
