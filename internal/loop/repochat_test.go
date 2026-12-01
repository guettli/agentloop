package loop

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/lock"
)

// writeRepoChatRunOutput writes an acpx-shaped output.json into runDir that
// agent.ReadResult parses as a successful run whose final message is text.
func writeRepoChatRunOutput(t *testing.T, runDir, text string) {
	t.Helper()
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"` + text + `"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestRepoChatKey proves the synthetic issue number a repo-chat run is
// dispatched under is stable, positive and sits far above the real (small,
// positive) issue-number space so it can never collide with a forge issue.
func TestRepoChatKey(t *testing.T) {
	t.Parallel()
	k := repoChatKey("4b963316ca04")
	if k < repoChatKeyBase {
		t.Fatalf("key %d below base %d", k, repoChatKeyBase)
	}
	if k != repoChatKey("4b963316ca04") {
		t.Fatalf("key not stable for the same chat id")
	}
	if repoChatKey("a") == repoChatKey("b") {
		t.Fatalf("distinct chat ids produced the same key")
	}
	// Every real tracker issue number is a small positive int; the synthetic
	// key must sit far above that space.
	if k <= 1_000_000 {
		t.Fatalf("synthetic key %d must sit far above real issue numbers", k)
	}
}

// TestRepoChatDispatch proves scanRepoChats starts a read-only agent run for a
// chat that carries an unanswered human message: a lock is taken, the delivered
// mark advances so the message folds in rather than re-dispatching, the prompt
// carries the read-only instructions plus the human's text, and no forge issue
// is ever created.
func TestRepoChatDispatch(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Config.Chat.Enabled = true
	// scanRepoChats is exercised directly here rather than through Run, so the
	// per-tick stats counter it bumps on dispatch must be initialised.
	r.stats = newTickStats()

	chatID := "abc123"
	cs := r.repoChatStore(chatID)
	if _, err := cs.Append(chatRoleUser, "guettli", "Where is the main entrypoint?", now()); err != nil {
		t.Fatal(err)
	}

	if err := r.scanRepoChats(context.Background()); err != nil {
		t.Fatalf("scanRepoChats: %v", err)
	}

	// A lock was written for the dispatched run.
	if _, ok, err := lock.Read(r.repoChatLockPath(chatID)); err != nil || !ok {
		t.Fatalf("expected repo-chat lock after dispatch; ok=%v err=%v", ok, err)
	}
	// The delivered mark advanced to the tip so a mid-run message folds into the
	// next turn instead of re-dispatching (issue #851 crash-safety contract).
	th, _, err := cs.Load()
	if err != nil {
		t.Fatal(err)
	}
	if th.DeliveredSeq != 1 {
		t.Fatalf("deliveredSeq = %d; want 1 after dispatch", th.DeliveredSeq)
	}
	// The prompt carries the read-only instructions and the human's message.
	runDir, ok, err := r.repoChatMeta(chatID).LatestRunDir()
	if !ok || err != nil {
		t.Fatalf("LatestRunDir = (%s, %v, %v)", runDir, ok, err)
	}
	promptBytes, err := os.ReadFile(filepath.Join(runDir, "prompt.md"))
	if err != nil {
		t.Fatalf("read prompt.md: %v", err)
	}
	prompt := string(promptBytes)
	if !strings.Contains(prompt, "READ-ONLY") {
		t.Fatalf("prompt missing read-only instruction:\n%s", prompt[:min(400, len(prompt))])
	}
	if !strings.Contains(prompt, "Where is the main entrypoint?") {
		t.Fatalf("prompt missing user message:\n%s", prompt[:min(400, len(prompt))])
	}
	if !strings.Contains(prompt, "the human in this chat.") {
		t.Fatalf("prompt missing trust note naming the chat user:\n%s", prompt)
	}
	// A repo chat has no forge issue: dispatching one must not create any.
	if len(f.issues) != 0 {
		t.Fatalf("repo chat must not create forge issues; got %d", len(f.issues))
	}
}

// TestRepoChatFinalizeAppendsReply proves that once a run's owner has exited,
// finalizeRepoChatRun reads the successful result, appends it to the thread as
// an agent message and releases the lock.
func TestRepoChatFinalizeAppendsReply(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Config.Chat.Enabled = true

	chatID := "chat1"
	cs := r.repoChatStore(chatID)
	if _, err := cs.Append(chatRoleUser, "guettli", "Explain the loop package.", now()); err != nil {
		t.Fatal(err)
	}
	// The dispatch that started this run already advanced the delivered mark.
	if err := cs.AdvanceDelivered(1); err != nil {
		t.Fatal(err)
	}
	// A finished run: a dead lock (PID 4000000 does not exist) plus a
	// successful output.
	runDir, err := r.repoChatMeta(chatID).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	writeRepoChatRunOutput(t, runDir, "The loop package drives the per-tick reconciliation.")
	if err := lock.Write(r.repoChatLockPath(chatID), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}

	if err := r.finalizeRepoChatRun(context.Background(), chatID); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	_, msgs, err := cs.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[1].Role != chatRoleAgent {
		t.Fatalf("messages = %+v; want a trailing agent reply", msgs)
	}
	if !strings.Contains(msgs[1].Text, "The loop package drives the per-tick reconciliation.") {
		t.Fatalf("agent reply text = %q", msgs[1].Text)
	}
	if _, ok, _ := lock.Read(r.repoChatLockPath(chatID)); ok {
		t.Fatalf("lock must be released after finalize")
	}
}

// TestRepoChatFinalizeFailureNote proves that a run which produced no usable
// reply records a system note (so the human learns the turn failed) rather than
// silently dropping their message.
func TestRepoChatFinalizeFailureNote(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Config.Chat.Enabled = true

	chatID := "chat-fail"
	cs := r.repoChatStore(chatID)
	if _, err := cs.Append(chatRoleUser, "guettli", "Anything?", now()); err != nil {
		t.Fatal(err)
	}
	if err := cs.AdvanceDelivered(1); err != nil {
		t.Fatal(err)
	}
	// A finished-but-empty run: the output file exists but carries no terminal
	// result, so ReadResult reports Success=false.
	runDir, err := r.repoChatMeta(chatID).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.repoChatLockPath(chatID), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}

	if err := r.finalizeRepoChatRun(context.Background(), chatID); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	_, msgs, err := cs.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[1].Role != chatRoleSystem {
		t.Fatalf("messages = %+v; want a trailing system note", msgs)
	}
	if msgs[1].Text != repoChatFailureNote {
		t.Fatalf("system note = %q; want the failure note", msgs[1].Text)
	}
}

// TestRepoChatNoDispatchWithoutUserMessage proves an agent- or system-only tail
// (a reply just appended, with nothing new from the human) does not start a run.
func TestRepoChatNoDispatchWithoutUserMessage(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, stub(t, "true"))
	r.Repo.Config.Chat.Enabled = true

	chatID := "chat2"
	cs := r.repoChatStore(chatID)
	if _, err := cs.Append(chatRoleAgent, "", "How can I help?", now()); err != nil {
		t.Fatal(err)
	}

	if err := r.dispatchRepoChat(context.Background(), chatID); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if _, ok, _ := lock.Read(r.repoChatLockPath(chatID)); ok {
		t.Fatalf("no run should be dispatched for an agent-only tail")
	}
}

// TestRepoChatDefersOnLiveLock proves that while a run is in flight a fresh user
// message does not start a second run: the delivered mark stays put so the
// message folds into the running turn (issue #1040 one-run-per-chat contract).
func TestRepoChatDefersOnLiveLock(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, stub(t, "true"))
	r.Repo.Config.Chat.Enabled = true

	chatID := "chat3"
	cs := r.repoChatStore(chatID)
	if _, err := cs.Append(chatRoleUser, "guettli", "Question?", now()); err != nil {
		t.Fatal(err)
	}
	// A run is already in flight (a real live process owns the lock).
	if err := lock.Write(r.repoChatLockPath(chatID), liveProc(t)); err != nil {
		t.Fatal(err)
	}

	if err := r.dispatchRepoChat(context.Background(), chatID); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	th, _, err := cs.Load()
	if err != nil {
		t.Fatal(err)
	}
	if th.DeliveredSeq != 0 {
		t.Fatalf("deliveredSeq = %d; want 0 (message folds into the running turn)", th.DeliveredSeq)
	}
	if _, ok, _ := r.repoChatMeta(chatID).LatestRunDir(); ok {
		t.Fatalf("no new run should be created while a run is live")
	}
}

// TestRepoChatScanDisabled proves the lane is inert when Chat.Enabled is false,
// even with a pending human message.
func TestRepoChatScanDisabled(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, stub(t, "true"))
	// Chat feature left disabled (the newRunner default).

	chatID := "chat4"
	cs := r.repoChatStore(chatID)
	if _, err := cs.Append(chatRoleUser, "guettli", "Hi?", now()); err != nil {
		t.Fatal(err)
	}

	if err := r.scanRepoChats(context.Background()); err != nil {
		t.Fatalf("scanRepoChats: %v", err)
	}
	if _, ok, _ := lock.Read(r.repoChatLockPath(chatID)); ok {
		t.Fatalf("disabled chat lane must not dispatch")
	}
}

// TestRepoChatFailureText proves a failed run's system note names the cause
// when we recognise it, so the human knows whether a resend can help (#1290).
// Auth is asserted both via acpx's classified errorKind and via a stderr tail
// on a run that crashed before writing a terminal result — the real incident
// that motivated the issue (OAuth expired, no error line in output.json).
func TestRepoChatFailureText(t *testing.T) {
	t.Parallel()
	const chunk = `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"half a thought"}}}}`
	cases := []struct {
		name   string
		output string
		stderr string
		want   string
	}{
		{"auth via errorKind",
			`{"jsonrpc":"2.0","id":"1","error":{"message":"Failed to authenticate","data":{"errorKind":"authentication_failed"}}}`,
			"", repoChatAuthNote},
		{"auth via stderr on a crash", chunk,
			"[acpx] session x · authentication_failed · OAuth session expired and could not be refreshed",
			repoChatAuthNote},
		{"crash", chunk, "", repoChatCrashNote},
		// #792: acpx's startup wrapper hides the quota error on stderr. The
		// chat must be told to wait for the reset, not to resend immediately
		// into a closed window — and the quota must beat the crash tie, since
		// the same failure leaves no terminal result.
		{"rate limit via stderr behind the startup wrapper",
			`{"jsonrpc":"2.0","id":"1","error":{"message":"Session queue owner failed to start for session b3b30f91"}}`,
			"You've hit your limit · resets 9am (UTC)", repoChatRateLimitNote},
		{"rate limit via stderr on a crash", chunk,
			"You've hit your limit · resets 9am (UTC)", repoChatRateLimitNote},
		// But a substantive error keeps its own diagnosis: a stale quota line
		// the agent already retried past must not reclassify it.
		{"stale quota line does not hijack a clean error",
			`{"jsonrpc":"2.0","id":"1","error":{"message":"tool failed: boom"}}`,
			"You've hit your limit · resets 9am (UTC)", repoChatErrorNotePrefix + "tool failed: boom"},
		{"rate limit", `{"jsonrpc":"2.0","id":"1","error":{"message":"429 quota exceeded","data":{"errorKind":"rate_limit"}}}`, "", repoChatRateLimitNote},
		{"transient", `{"jsonrpc":"2.0","id":"1","error":{"message":"stream idle timeout"}}`, "", repoChatTransientNote},
		{"clean error", `{"jsonrpc":"2.0","id":"1","error":{"message":"tool failed: boom\nsecond line"}}`, "",
			repoChatErrorNotePrefix + "tool failed: boom"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, agent.OutputFile), []byte(c.output+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if c.stderr != "" {
				if err := os.WriteFile(filepath.Join(dir, agent.StderrFile), []byte(c.stderr+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if got := repoChatFailureText(dir, true); got != c.want {
				t.Fatalf("failure text = %q, want %q", got, c.want)
			}
		})
	}
	// A chat that never dispatched a run falls back to the generic note.
	if got := repoChatFailureText(t.TempDir(), false); got != repoChatFailureNote {
		t.Fatalf("no-run text = %q, want the generic note", got)
	}
}

// classifyingDispatcher returns canned Classify and Diagnostics verdicts while
// delegating liveness/teardown to the detached-subprocess model, so the
// repo-chat failure path can be exercised against a known Pod-level diagnosis
// (issue #1280). localTestDispatcher supplies the untouched methods.
type classifyingDispatcher struct {
	localTestDispatcher
	sf   agent.StartFailure
	ok   bool
	diag agent.WorkerDiagnostics
}

func (d classifyingDispatcher) Classify(context.Context, lock.Info) (agent.StartFailure, bool, error) {
	return d.sf, d.ok, nil
}

func (d classifyingDispatcher) Diagnostics(context.Context, lock.Info) (agent.WorkerDiagnostics, error) {
	return d.diag, nil
}

// finalizeFailedRepoChat drives a chat through finalizeRepoChatRun with a dead
// worker lock and the given run output/stderr, returning the trailing system
// note and the run directory so a test can assert on the note plus any on-disk
// diagnostics. It captures the shared setup the failure-path tests need.
func finalizeFailedRepoChat(t *testing.T, r *Runner, chatID, output, stderr string) (string, string) {
	t.Helper()
	cs := r.repoChatStore(chatID)
	if _, err := cs.Append(chatRoleUser, "guettli", "Anything?", now()); err != nil {
		t.Fatal(err)
	}
	if err := cs.AdvanceDelivered(1); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.repoChatMeta(chatID).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(output), 0o644); err != nil {
		t.Fatal(err)
	}
	if stderr != "" {
		if err := os.WriteFile(filepath.Join(runDir, agent.StderrFile), []byte(stderr), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A dead PID with Match set: the worker Job is gone (teardown pass) but the
	// run reached a real worker, so Classify/Diagnostics run.
	if err := lock.Write(r.repoChatLockPath(chatID), lock.Info{PID: 4000000, Match: "worker"}); err != nil {
		t.Fatal(err)
	}
	if err := r.finalizeRepoChatRun(context.Background(), chatID); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	_, msgs, err := cs.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[1].Role != chatRoleSystem {
		t.Fatalf("messages = %+v; want a trailing system note", msgs)
	}
	return msgs[1].Text, runDir
}

// TestRepoChatFailureLogsAuth proves an auth failure surfaces the auth note and
// the daemon log carries the "repo chat: run failed" line with auth=true — the
// #1280 ask that a fleet-wide credential expiry no longer hides behind a generic
// note with nothing in the log.
func TestRepoChatFailureLogsAuth(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Config.Chat.Enabled = true
	logs := captureLog(t)

	// A crash (a chunk, no terminal line) whose stderr carries the acpx auth
	// line: auth must win the tie over crash.
	chunk := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"half"}}}}` + "\n"
	note, _ := finalizeFailedRepoChat(t, r, "chat-auth", chunk,
		"[acpx] session x · authentication_failed · OAuth session expired and could not be refreshed\n")

	if note != repoChatAuthNote {
		t.Fatalf("note = %q; want the auth note", note)
	}
	if s := logs.String(); !strings.Contains(s, "repo chat: run failed") || !strings.Contains(s, "auth=true") {
		t.Fatalf("expected a run-failed log with auth=true, got %q", s)
	}
}

// TestRepoChatFailureInfra proves a worker that never reached the agent is
// classified as infra: the note steers the human to "temporary infrastructure
// problem", the log records classified=true, and the same start-failure.json /
// worker-pod.log the issue lane writes (issue #671) land next to the run so the
// AgentLoop per-run view shows the cause without exec-ing the PVC.
func TestRepoChatFailureInfra(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Config.Chat.Enabled = true
	r.Dispatcher = classifyingDispatcher{
		sf:   agent.StartFailure{Reason: "ImagePullBackOff", Message: "back-off pulling image", AgentStarted: false},
		ok:   true,
		diag: agent.WorkerDiagnostics{PodLog: []byte("could not pull image\n")},
	}
	logs := captureLog(t)

	// No output at all: an infra start failure leaves no agent-side result.
	note, runDir := finalizeFailedRepoChat(t, r, "chat-infra", "", "")

	if note != repoChatInfraNote {
		t.Fatalf("note = %q; want the infra note", note)
	}
	if s := logs.String(); !strings.Contains(s, "repo chat: run failed") || !strings.Contains(s, "classified=true") {
		t.Fatalf("expected a run-failed log with classified=true, got %q", s)
	}
	if _, err := os.Stat(filepath.Join(runDir, StartFailureFile)); err != nil {
		t.Fatalf("start-failure.json not written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, WorkerPodLogFile)); err != nil {
		t.Fatalf("worker-pod.log not written: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(runDir, StartFailureFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "ImagePullBackOff") || !strings.Contains(string(data), agent.KindChat) {
		t.Fatalf("start-failure.json = %s; want the infra reason and the chat kind", data)
	}
}

// TestRepoChatFailureUnclassifiedLogsStderr proves an agent-side preflight
// rejection (the runstore keyspace / save-credential-EOF class the issue calls
// out) keeps the generic note — a resend can help — but the daemon log still
// carries the stderr tail so an operator sees the real cause without reading the
// PVC.
func TestRepoChatFailureUnclassifiedLogsStderr(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Config.Chat.Enabled = true
	logs := captureLog(t)

	// Empty output.json (no terminal result) plus a preflight-rejection stderr
	// line. localTestDispatcher.Classify reports no infra signal, so this stays
	// unclassified and agent-side.
	note, _ := finalizeFailedRepoChat(t, r, "chat-preflight", "",
		"write preflight failure: run-1 does not match r/issues/2/run-ts\n")

	if note != repoChatFailureNote {
		t.Fatalf("note = %q; want the generic note", note)
	}
	if s := logs.String(); !strings.Contains(s, "repo chat: run failed") || !strings.Contains(s, "write preflight failure") {
		t.Fatalf("expected a run-failed log carrying the stderr tail, got %q", s)
	}
}

// TestRepoChatFailureEmptySuccessIsBenign proves a run that succeeded but
// produced an empty reply keeps the neutral note and does NOT raise an
// error-level failure log — a benign "no answer" must not read as a failure
// (regression guard for the #1280 restructure).
func TestRepoChatFailureEmptySuccessIsBenign(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Config.Chat.Enabled = true
	logs := captureLog(t)

	// A terminal result that consumed output tokens but produced no assistant
	// message: ReadResult reports Success=true, yet the trimmed reply is empty.
	empty := `{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn","usage":{"outputTokens":5}}}` + "\n"
	note, _ := finalizeFailedRepoChat(t, r, "chat-empty", empty, "")

	if note != repoChatFailureNote {
		t.Fatalf("note = %q; want the generic note", note)
	}
	if s := logs.String(); strings.Contains(s, "repo chat: run failed") {
		t.Fatalf("empty-but-successful reply must not log a failure, got %q", s)
	}
}

// TestRepoChatFailureNoRunNoPanic proves a lock with no run directory tears down
// with the generic note and no panic — the defensive branch in
// finalizeRepoChatRun never reaches repoChatFailureBody.
func TestRepoChatFailureNoRunNoPanic(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Config.Chat.Enabled = true

	chatID := "chat-norun"
	cs := r.repoChatStore(chatID)
	if _, err := cs.Append(chatRoleUser, "guettli", "Anything?", now()); err != nil {
		t.Fatal(err)
	}
	if err := cs.AdvanceDelivered(1); err != nil {
		t.Fatal(err)
	}
	// A dead lock but no run directory ever created.
	if err := lock.Write(r.repoChatLockPath(chatID), lock.Info{PID: 4000000, Match: "worker"}); err != nil {
		t.Fatal(err)
	}
	if err := r.finalizeRepoChatRun(context.Background(), chatID); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	_, msgs, err := cs.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[1].Role != chatRoleSystem || msgs[1].Text != repoChatFailureNote {
		t.Fatalf("want a trailing generic note, got %+v", msgs)
	}
}

// TestRepoChatFinalizeEarlyReply proves the append-on-terminal path (#1295):
// once a run's output carries a terminal result the reply is posted even while
// the worker Job is still live (uploading its snapshot); teardown waits for the
// Job to exit; and neither a redundant finalize nor the teardown pass
// double-posts.
func TestRepoChatFinalizeEarlyReply(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Config.Chat.Enabled = true
	ctx := context.Background()

	chatID := "chat-early"
	cs := r.repoChatStore(chatID)
	if _, err := cs.Append(chatRoleUser, "guettli", "Explain the loop.", now()); err != nil {
		t.Fatal(err)
	}
	if err := cs.AdvanceDelivered(1); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.repoChatMeta(chatID).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	writeRepoChatRunOutput(t, runDir, "The loop reconciles each tick.")
	// A live lock stands in for a worker Job still uploading its snapshot.
	if err := lock.Write(r.repoChatLockPath(chatID), liveProc(t)); err != nil {
		t.Fatal(err)
	}

	// Job still live: the reply is posted now, teardown is deferred.
	if err := r.finalizeRepoChatRun(ctx, chatID); err != nil {
		t.Fatalf("finalize (live): %v", err)
	}
	_, msgs, err := cs.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[1].Role != chatRoleAgent || !strings.Contains(msgs[1].Text, "reconciles") {
		t.Fatalf("want an early agent reply, got %+v", msgs)
	}
	if _, ok, _ := lock.Read(r.repoChatLockPath(chatID)); !ok {
		t.Fatalf("lock must NOT be released while the Job is live")
	}

	// A redundant finalize while still live must not double-post.
	if err := r.finalizeRepoChatRun(ctx, chatID); err != nil {
		t.Fatalf("finalize (redundant): %v", err)
	}
	if _, msgs, _ = cs.Load(); len(msgs) != 2 {
		t.Fatalf("double-post while live: want 2 messages, got %d", len(msgs))
	}

	// Worker exits (Job gone): teardown runs, the reply is not re-posted, and
	// the lock is released.
	if err := lock.Write(r.repoChatLockPath(chatID), lock.Info{PID: 4000000, Match: "no-such-proc"}); err != nil {
		t.Fatal(err)
	}
	if err := r.finalizeRepoChatRun(ctx, chatID); err != nil {
		t.Fatalf("finalize (teardown): %v", err)
	}
	if _, msgs, _ = cs.Load(); len(msgs) != 2 {
		t.Fatalf("teardown re-posted: want 2 messages, got %d", len(msgs))
	}
	if _, ok, _ := lock.Read(r.repoChatLockPath(chatID)); ok {
		t.Fatalf("lock must be released after the Job is gone")
	}
}

// TestRepoChatFinalizeWaitsWhileStreaming proves a live run whose output has no
// terminal result yet (still streaming) is left untouched: no reply, no
// teardown — the finalize wake simply waits for the run to finish.
func TestRepoChatFinalizeWaitsWhileStreaming(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Config.Chat.Enabled = true
	ctx := context.Background()

	chatID := "chat-streaming"
	cs := r.repoChatStore(chatID)
	if _, err := cs.Append(chatRoleUser, "guettli", "Working?", now()); err != nil {
		t.Fatal(err)
	}
	if err := cs.AdvanceDelivered(1); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.repoChatMeta(chatID).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	// A partial stream: a message chunk but no terminal result line.
	partial := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"still working"}}}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(partial), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.repoChatLockPath(chatID), liveProc(t)); err != nil {
		t.Fatal(err)
	}

	if err := r.finalizeRepoChatRun(ctx, chatID); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	_, msgs, err := cs.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 {
		t.Fatalf("mid-stream must not post a reply, got %+v", msgs)
	}
	if _, ok, _ := lock.Read(r.repoChatLockPath(chatID)); !ok {
		t.Fatalf("lock must remain while the run is still streaming")
	}
}

// TestRepoChatFinalizeCrashWaitsThenPosts proves a crashed run (a partial
// output.json with no terminal result) is not posted while the Job still reads
// live — a crash is indistinguishable from mid-stream until the Job exits — and
// that once the Job is gone the classified crash note is posted exactly once
// and the run is torn down (issue #1295).
func TestRepoChatFinalizeCrashWaitsThenPosts(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Config.Chat.Enabled = true
	ctx := context.Background()

	chatID := "chat-crash"
	cs := r.repoChatStore(chatID)
	if _, err := cs.Append(chatRoleUser, "guettli", "Anything?", now()); err != nil {
		t.Fatal(err)
	}
	if err := cs.AdvanceDelivered(1); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.repoChatMeta(chatID).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	// A crash signature: a message chunk parsed, but no terminal result line.
	partial := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"half a thought"}}}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(partial), 0o644); err != nil {
		t.Fatal(err)
	}

	// Job still live: a crash is indistinguishable from streaming, so wait.
	if err := lock.Write(r.repoChatLockPath(chatID), liveProc(t)); err != nil {
		t.Fatal(err)
	}
	if err := r.finalizeRepoChatRun(ctx, chatID); err != nil {
		t.Fatalf("finalize (live crash): %v", err)
	}
	if _, msgs, _ := cs.Load(); len(msgs) != 1 {
		t.Fatalf("crash-while-live must not post, got %d messages", len(msgs))
	}

	// Job gone: the crash note is posted once and the lock released.
	if err := lock.Write(r.repoChatLockPath(chatID), lock.Info{PID: 4000000, Match: "no-such-proc"}); err != nil {
		t.Fatal(err)
	}
	if err := r.finalizeRepoChatRun(ctx, chatID); err != nil {
		t.Fatalf("finalize (job gone): %v", err)
	}
	_, msgs, err := cs.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[1].Role != chatRoleSystem || msgs[1].Text != repoChatCrashNote {
		t.Fatalf("want a single trailing crash note, got %+v", msgs)
	}
	if _, ok, _ := lock.Read(r.repoChatLockPath(chatID)); ok {
		t.Fatalf("lock must be released after teardown")
	}
}

// TestRepoChatFinalizeResendAfterTeardown proves the per-run replied marker is
// cleared on teardown so a chat's next run (a resend) posts its own reply
// rather than being mistaken for already-posted (issue #1295).
func TestRepoChatFinalizeResendAfterTeardown(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Config.Chat.Enabled = true
	ctx := context.Background()

	chatID := "chat-resend"
	cs := r.repoChatStore(chatID)
	if _, err := cs.Append(chatRoleUser, "guettli", "First?", now()); err != nil {
		t.Fatal(err)
	}
	if err := cs.AdvanceDelivered(1); err != nil {
		t.Fatal(err)
	}
	// Run 1: finished, Job gone → reply posted, torn down, marker cleared.
	run1, err := r.repoChatMeta(chatID).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	writeRepoChatRunOutput(t, run1, "First answer.")
	if err := lock.Write(r.repoChatLockPath(chatID), lock.Info{PID: 4000000, Match: "gone"}); err != nil {
		t.Fatal(err)
	}
	if err := r.finalizeRepoChatRun(ctx, chatID); err != nil {
		t.Fatal(err)
	}

	// Run 2 (a resend): a fresh run dir + a live lock, terminal output.
	run2, err := r.repoChatMeta(chatID).CreateRun(now().Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	writeRepoChatRunOutput(t, run2, "Second answer.")
	if err := lock.Write(r.repoChatLockPath(chatID), liveProc(t)); err != nil {
		t.Fatal(err)
	}
	if err := r.finalizeRepoChatRun(ctx, chatID); err != nil {
		t.Fatal(err)
	}

	_, msgs, err := cs.Load()
	if err != nil {
		t.Fatal(err)
	}
	// user + first answer + second answer.
	if len(msgs) != 3 || !strings.Contains(msgs[2].Text, "Second answer.") {
		t.Fatalf("resend not posted; messages = %+v", msgs)
	}
}
