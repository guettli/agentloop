package webui

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/runstore"
	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// TestRepoChatPhase proves the tail of the transcript is classified into the
// coarse phase the UI shows (issue #1288).
func TestRepoChatPhase(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		entries []agent.Entry
		want    apiv1.RepoChatRunViewPhase
	}{
		{"empty", nil, apiv1.RepoChatRunViewPhaseStarting},
		{"tool running", []agent.Entry{
			{Kind: agent.EntryToolCall, Tool: "Bash", Title: "run tests", Status: "in_progress"},
		}, apiv1.RepoChatRunViewPhaseTool},
		{"writing reply", []agent.Entry{
			{Kind: agent.EntryToolCall, Tool: "Read", Title: "read main.go", Status: "completed"},
			{Kind: agent.EntryAgentMessage, Text: "The loop package drives the tick."},
		}, apiv1.RepoChatRunViewPhaseWriting},
		{"between tools", []agent.Entry{
			{Kind: agent.EntryToolCall, Tool: "Bash", Title: "grep", Status: "completed"},
		}, apiv1.RepoChatRunViewPhaseThinking},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got := repoChatPhase(agent.Transcript{Entries: c.entries})
			if got != c.want {
				t.Fatalf("phase = %q, want %q", got, c.want)
			}
		})
	}
}

// TestRepoChatSteps proves the activity strip carries the trailing tool/message
// steps, capped, with tool status preserved and protocol scaffolding skipped.
func TestRepoChatSteps(t *testing.T) {
	t.Parallel()
	entries := []agent.Entry{
		{Kind: agent.EntryUserMessage, Text: "the prompt"},        // skipped
		{Kind: agent.EntryAgentThought, Text: "thinking to self"}, // skipped
		{Kind: agent.EntryToolCall, Tool: "Bash", Title: "step-a", Status: "completed"},
		{Kind: agent.EntryError, Text: "some error"}, // skipped
		{Kind: agent.EntryAgentMessage, Text: "line one\nline two"},
	}
	steps := repoChatSteps(agent.Transcript{Entries: entries})
	if len(steps) != 2 {
		t.Fatalf("steps = %+v, want 2 (the tool + the message)", steps)
	}
	if steps[0].Kind != apiv1.RepoChatActivityStepKindTool || steps[0].Title != "step-a" {
		t.Fatalf("step 0 = %+v, want tool step-a", steps[0])
	}
	if steps[0].Status == nil || *steps[0].Status != "completed" {
		t.Fatalf("step 0 status = %v, want completed", steps[0].Status)
	}
	if steps[1].Kind != apiv1.RepoChatActivityStepKindMessage || steps[1].Title != "line one line two" {
		t.Fatalf("step 1 = %+v, want whitespace-collapsed message", steps[1])
	}
}

// TestRepoChatStepsCap proves the strip keeps only the last repoChatActivitySteps.
func TestRepoChatStepsCap(t *testing.T) {
	t.Parallel()
	var entries []agent.Entry
	for i := range 20 {
		entries = append(entries, agent.Entry{
			Kind: agent.EntryToolCall, Tool: "Bash", Title: "step-" + strconv.Itoa(i), Status: "completed",
		})
	}
	steps := repoChatSteps(agent.Transcript{Entries: entries})
	if len(steps) != repoChatActivitySteps {
		t.Fatalf("steps = %d, want %d", len(steps), repoChatActivitySteps)
	}
	if steps[len(steps)-1].Title != "step-19" {
		t.Fatalf("last step = %q, want the most recent (step-19)", steps[len(steps)-1].Title)
	}
}

// TestClampTitle proves an over-long title is truncated with an ellipsis and a
// short one is returned unchanged.
func TestClampTitle(t *testing.T) {
	t.Parallel()
	if got := clampTitle("short"); got != "short" {
		t.Fatalf("clampTitle(short) = %q", got)
	}
	long := strings.Repeat("x", repoChatStepTitleMax+50)
	got := clampTitle(long)
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("clampTitle(long) = %q, want trailing ellipsis", got)
	}
	if runes := []rune(got); len(runes) > repoChatStepTitleMax+1 {
		t.Fatalf("clampTitle(long) kept %d runes, want <= %d", len(runes), repoChatStepTitleMax+1)
	}
}

// TestRepoChatRunViewIdle proves a chat with no live run reports no run view —
// both directly and on the wire (RepoChatView.run is null).
func TestRepoChatRunViewIdle(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	id := createOneRepoChat(t, s, "demo", "")

	if rv := s.cfg.Data.repoChatRunView("demo", id); rv != nil {
		t.Fatalf("idle chat run view = %+v, want nil", rv)
	}

	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/chats/"+id, "")
	if w.Code != http.StatusOK {
		t.Fatalf("get chat status %d — body=%s", w.Code, w.Body.String())
	}
	var view apiv1.RepoChatView
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if view.Run != nil {
		t.Fatalf("idle chat view.Run = %+v, want nil", view.Run)
	}
}

// TestRepoChatRunViewLive proves that with a live lock and a run transcript, the
// projection reports the in-flight phase and the activity steps — resolving the
// run dir through the same runstore.ChatRunKey the loop dispatches under.
func TestRepoChatRunViewLive(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	id := createOneRepoChat(t, s, "demo", "")

	dataDir := s.cfg.Data.DataDir
	// A live lock under the chat's agent/ subdir, mirroring the loop lane.
	lockPath := filepath.Join(repoChatDir(dataDir, "demo", id), repoChatAgentDirName, repoChatLockFile)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(lockPath, *liveLockInfo(t)); err != nil {
		t.Fatal(err)
	}
	// A run dir under the chat-runs keyspace with an in-flight tool call.
	metaDir := filepath.Join(dataDir, "demo", runstore.ChatRunsDirName,
		strconv.Itoa(runstore.ChatRunKey(id))+MetaSuffix)
	runDir, err := meta.New(metaDir).CreateRun(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"_meta":{"claudeCode":{"toolName":"Bash"}},"toolCallId":"t1","sessionUpdate":"tool_call","status":"in_progress","title":"run the tests","kind":"execute","content":[]}}}
`
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	rv := s.cfg.Data.repoChatRunView("demo", id)
	if rv == nil {
		t.Fatalf("live chat run view = nil, want a view")
	}
	if rv.Phase != apiv1.RepoChatRunViewPhaseTool {
		t.Fatalf("phase = %q, want tool", rv.Phase)
	}
	if rv.Steps == nil || len(*rv.Steps) != 1 || (*rv.Steps)[0].Title != "run the tests" {
		t.Fatalf("steps = %+v, want the one in-flight tool", rv.Steps)
	}
	if rv.StartedAt == nil {
		t.Fatalf("startedAt = nil, want the run dir timestamp")
	}
}
