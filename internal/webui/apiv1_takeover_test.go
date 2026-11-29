package webui

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/k8s"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/loop"
	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/webui/apiv1"
	"github.com/guettli/agentloop/internal/webui/store"
)

// takeoverServer is a daemon whose demo issue 5 is done (on the demo plan
// prompt's output label) with an open PR #9 on its agent branch.
func takeoverServer(t *testing.T) (*Server, *fakeWorkspaces, *meta.Store, *[]string) {
	t.Helper()
	s, _ := newTestServerWithConfigDB(t)
	fake := &fakeWorkspaces{}
	s.cfg.Workspaces = fake
	s.cfg.TokenEncKey = make([]byte, 32)
	s.cfg.Origins = []string{"https://al.example"}
	labels := []string{"loop/plan-done"}
	s.cfg.Data.IssueMirror = func(loopName string, n int, _ bool) IssueMirrorRow {
		return IssueMirrorRow{OK: loopName == "demo" && n == 5, State: "open", Labels: labels}
	}
	s.cfg.Data.PRState = func(_ string, pr int) (string, bool) { return "open", pr == 9 }
	s.cfg.Data.PRLookup = func(_ string, pr int) (PRInfo, bool) {
		return PRInfo{Number: 9, HeadBranch: "issue-5-fix", HeadSHA: "agent111"}, pr == 9
	}
	st := meta.New(seedIssueMeta(t, s, "demo", 5))
	if err := st.Set("code-pr-number", "9"); err != nil {
		t.Fatal(err)
	}
	return s, fake, st, &labels
}

func TestAPIv1TakeoverAndHandback(t *testing.T) {
	s, fake, st, _ := takeoverServer(t)
	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return now })

	w := authedAPIAs(t, s, "bob", http.MethodPost, "/api/v1/loops/demo/issues/5/takeover", "")
	if w.Code != http.StatusCreated {
		t.Fatalf("takeover: %d %s", w.Code, w.Body)
	}
	var tk apiv1.IssueTakeover
	decode(t, w, &tk)
	if tk.Hold.Owner != "bob" || tk.Hold.Branch != "issue-5-fix" || tk.Workspace.Name != "ws-demo-abcdef" {
		t.Errorf("takeover = %+v", tk)
	}
	if len(fake.reqs) != 1 || fake.reqs[0].Branch != "issue-5-fix" || fake.reqs[0].Owner != "bob" ||
		fake.reqs[0].GitURL != "https://al.example/workspace-git/demo" || fake.reqs[0].GitToken == "" {
		t.Errorf("workspace request = %+v", fake.reqs)
	}
	hold, err := loop.ReadDevHold(st)
	if err != nil || hold == nil || hold.Workspace != "ws-demo-abcdef" || hold.HeadSHA != "agent111" || !hold.Since.Equal(now) {
		t.Fatalf("hold = %+v %v", hold, err)
	}

	// A second takeover is refused.
	if w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/5/takeover", ""); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "bob has already") {
		t.Errorf("second takeover: %d %s", w.Code, w.Body)
	}
	w = authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues/5/takeover", "")
	var state apiv1.IssueTakeoverState
	decode(t, w, &state)
	if state.Hold == nil || state.Hold.Owner != "bob" || state.Handback != nil {
		t.Errorf("state = %+v", state)
	}

	// A read token can look but not take over or hand back.
	_, readTok, err := s.cfg.Store.NewToken("bob", "t", []string{store.TokenScopeRead}, now.Add(time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/loops/demo/issues/5/handback", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+readTok)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("handback with a read token: %d", rec.Code)
	}

	now = now.Add(time.Hour)
	w = authedAPIAs(t, s, "bob", http.MethodPost, "/api/v1/loops/demo/issues/5/handback", `{"message":"done, add docs","deleteWorkspace":true}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("handback: %d %s", w.Code, w.Body)
	}
	hb, err := loop.ReadDevHandback(st)
	if err != nil || hb == nil || hb.By != "bob" || hb.FromSHA != "agent111" || hb.Message != "done, add docs" || !hb.Since.Equal(now.Add(-time.Hour)) {
		t.Fatalf("handback = %+v %v", hb, err)
	}
	if h, _ := loop.ReadDevHold(st); h != nil {
		t.Errorf("hold kept after handback: %+v", h)
	}
	if fmt.Sprint(fake.deleted) != "[demo ws-demo-abcdef]" {
		t.Errorf("deleted = %v", fake.deleted)
	}
	if w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/5/handback", `{}`); w.Code != http.StatusConflict {
		t.Errorf("handback without a takeover: %d", w.Code)
	}

	// Taken over again before the agent got the handback: the second
	// handback carries both.
	if w := authedAPIAs(t, s, "carol", http.MethodPost, "/api/v1/loops/demo/issues/5/takeover", ""); w.Code != http.StatusCreated {
		t.Fatalf("re-takeover: %d %s", w.Code, w.Body)
	}
	if w := authedAPIAs(t, s, "carol", http.MethodPost, "/api/v1/loops/demo/issues/5/handback", `{"message":"and a test"}`); w.Code != http.StatusAccepted {
		t.Fatalf("second handback: %d %s", w.Code, w.Body)
	}
	hb, _ = loop.ReadDevHandback(st)
	if hb.By != "carol" || hb.Message != "done, add docs\n\nand a test" || !hb.Since.Equal(now.Add(-time.Hour)) {
		t.Errorf("merged handback = %+v", hb)
	}
	if len(fake.deleted) != 1 {
		t.Errorf("workspace deleted without deleteWorkspace: %v", fake.deleted)
	}

	// Someone else may hand back, but not delete the owner's workspace.
	if w := authedAPIAs(t, s, "carol", http.MethodPost, "/api/v1/loops/demo/issues/5/takeover", ""); w.Code != http.StatusCreated {
		t.Fatalf("third takeover: %d %s", w.Code, w.Body)
	}
	if w := authedAPIAs(t, s, "dave", http.MethodPost, "/api/v1/loops/demo/issues/5/handback", `{"deleteWorkspace":true}`); w.Code != http.StatusAccepted {
		t.Fatalf("handback by another user: %d %s", w.Code, w.Body)
	}
	if len(fake.deleted) != 1 {
		t.Errorf("another user deleted the owner's workspace: %v", fake.deleted)
	}
}

func TestAPIv1TakeoverRefusals(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, s *Server, st *meta.Store, labels *[]string, fake *fakeWorkspaces)
		code  int
		want  string
	}{
		{"agent running", func(t *testing.T, s *Server, st *meta.Store, _ *[]string, _ *fakeWorkspaces) {
			// A Kubernetes worker's lock: a Job name, no PID to probe.
			if err := lock.Write(filepath.Join(st.Dir(), "agent.lock"), lock.Info{Match: "agentloop-demo-issue-5-run-x"}); err != nil {
				t.Fatal(err)
			}
		}, http.StatusConflict, "active"},
		{"not done", func(_ *testing.T, _ *Server, _ *meta.Store, labels *[]string, _ *fakeWorkspaces) {
			*labels = []string{"loop/plan-in-process"}
		}, http.StatusConflict, "not done"},
		{"escalated", func(_ *testing.T, _ *Server, _ *meta.Store, labels *[]string, _ *fakeWorkspaces) {
			*labels = append(*labels, loop.SupervisorLabel)
		}, http.StatusConflict, "escalated"},
		{"no PR", func(t *testing.T, _ *Server, st *meta.Store, _ *[]string, _ *fakeWorkspaces) {
			if err := st.Delete("code-pr-number"); err != nil {
				t.Fatal(err)
			}
		}, http.StatusConflict, "no code PR"},
		{"PR closed", func(_ *testing.T, s *Server, _ *meta.Store, _ *[]string, _ *fakeWorkspaces) {
			s.cfg.Data.PRState = func(string, int) (string, bool) { return "merged", true }
		}, http.StatusConflict, "not open"},
		{"foreign branch", func(_ *testing.T, s *Server, _ *meta.Store, _ *[]string, _ *fakeWorkspaces) {
			s.cfg.Data.PRLookup = func(string, int) (PRInfo, bool) { return PRInfo{Number: 9, HeadBranch: "main"}, true }
		}, http.StatusConflict, "not this issue's agent branch"},
		{"stranger's PR", func(_ *testing.T, s *Server, _ *meta.Store, _ *[]string, _ *fakeWorkspaces) {
			s.cfg.Data.PRLookup = func(string, int) (PRInfo, bool) {
				return PRInfo{Number: 9, HeadBranch: "issue-5-fix", Author: "mallory"}, true
			}
		}, http.StatusConflict, "not on this loop's allowlist"},
		{"pool missing", func(_ *testing.T, _ *Server, _ *meta.Store, _ *[]string, fake *fakeWorkspaces) {
			fake.err = k8s.ErrWorkspacesNotReady
		}, http.StatusConflict, "pool"},
		{"backend down", func(_ *testing.T, _ *Server, _ *meta.Store, _ *[]string, fake *fakeWorkspaces) {
			fake.err = fmt.Errorf("boom")
		}, http.StatusBadGateway, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, fake, st, labels := takeoverServer(t)
			c.setup(t, s, st, labels, fake)
			w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/5/takeover", "")
			if w.Code != c.code || !strings.Contains(w.Body.String(), c.want) {
				t.Errorf("%d %s, want %d containing %q", w.Code, w.Body, c.code, c.want)
			}
			if h, _ := loop.ReadDevHold(st); h != nil {
				t.Errorf("a refused takeover left a hold: %+v", h)
			}
		})
	}
	s, _, _, _ := takeoverServer(t)
	if w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/6/takeover", ""); w.Code != http.StatusNotFound {
		t.Errorf("unknown issue: %d", w.Code)
	}
}

func TestAgentRunPresent(t *testing.T) {
	dir := t.TempDir()
	check := func(name string, want bool) {
		t.Helper()
		if got, err := agentRunPresent(dir); err != nil || got != want {
			t.Errorf("%s: running=%v err=%v, want %v", name, got, err, want)
		}
	}
	check("no lock", false)
	if err := lock.Write(filepath.Join(dir, "agent.lock"), lock.Info{Match: "agentloop-demo-issue-5-run-x"}); err != nil {
		t.Fatal(err)
	}
	check("Kubernetes lock (no PID)", true)
	if err := lock.Write(filepath.Join(dir, "agent.lock"), lock.Info{PID: 999999999, Match: "x"}); err != nil {
		t.Fatal(err)
	}
	check("local lock with a dead PID", false)
}

// A chat message during a Kubernetes run is folded into the run, not refused
// as idle (#1537): the lock has no PID.
func TestChatIsIdleKubernetesLock(t *testing.T) {
	dir := t.TempDir()
	if err := lock.Write(filepath.Join(dir, "agent.lock"), lock.Info{Match: "agentloop-demo-issue-5-run-x"}); err != nil {
		t.Fatal(err)
	}
	if idle, err := chatIsIdle(dir, "demo", 5, nil); err != nil || idle {
		t.Errorf("idle=%v err=%v, want busy", idle, err)
	}
	if err := lock.Write(filepath.Join(dir, "agent.lock"), lock.Info{PID: 999999999, Match: "x"}); err != nil {
		t.Fatal(err)
	}
	// Stale local lock, no prompt: idle.
	if idle, err := chatIsIdle(dir, "demo", 5, nil); err != nil || !idle {
		t.Errorf("stale lock: idle=%v err=%v, want idle", idle, err)
	}
}
