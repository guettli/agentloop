package webhook

import (
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/forgemirror"
)

func evt(p Provider, name string) Event { return Event{Provider: p, Name: name, Relevant: true} }

func keyStrings(keys []forgemirror.ResourceKey) []string {
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = k.String()
	}
	return out
}

func TestResourceKeysGitHub(t *testing.T) {
	resolve := func(sha, branch string) (int, bool) {
		if sha == "abc123" || branch == "feature" {
			return 77, true
		}
		return 0, false
	}
	cases := []struct {
		name string
		ev   Event
		body string
		want []string
	}{
		{"issue", evt(GitHub, "issues"), `{"issue":{"number":142}}`, []string{"issues/142"}},
		{"issue comment", evt(GitHub, "issue_comment"), `{"issue":{"number":142}}`, []string{"issues/142/comments"}},
		{"pr comment", evt(GitHub, "issue_comment"), `{"issue":{"number":77,"pull_request":{}}}`, []string{"pulls/77/comments"}},
		{"pull_request", evt(GitHub, "pull_request"), `{"pull_request":{"number":77,"head":{"sha":"abc123","ref":"feature"}}}`, []string{"pulls/77"}},
		{"pull_request_review", evt(GitHub, "pull_request_review"), `{"pull_request":{"number":77}}`, []string{"pulls/77"}},
		{"check_run", evt(GitHub, "check_run"), `{"check_run":{"head_sha":"abc123"}}`, []string{"pulls/77/ci"}},
		{"workflow_run", evt(GitHub, "workflow_run"), `{"workflow_run":{"head_sha":"abc123","head_branch":"feature"}}`, []string{"pulls/77/ci"}},
		{"status matched", evt(GitHub, "status"), `{"sha":"abc123","branches":[{"name":"feature"}]}`, []string{"pulls/77/ci"}},
		{"status no PR", evt(GitHub, "status"), `{"sha":"nope","branches":[{"name":"other"}]}`, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := keyStrings(ResourceKeys(c.ev, []byte(c.body), resolve))
			if !equalStrings(got, c.want) {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestResourceKeysGitLab(t *testing.T) {
	resolve := func(sha, branch string) (int, bool) {
		if sha == "deadbeef" {
			return 9, true
		}
		return 0, false
	}
	cases := []struct {
		name string
		ev   Event
		body string
		want []string
	}{
		{"issue", evt(GitLab, "issue"), `{"object_attributes":{"iid":12}}`, []string{"issues/12"}},
		{"merge_request", evt(GitLab, "merge_request"), `{"object_attributes":{"iid":9}}`, []string{"pulls/9"}},
		{"note on issue", evt(GitLab, "note"), `{"object_attributes":{"noteable_type":"Issue"},"issue":{"iid":12}}`, []string{"issues/12/comments"}},
		{"note on MR", evt(GitLab, "note"), `{"object_attributes":{"noteable_type":"MergeRequest"},"merge_request":{"iid":9}}`, []string{"pulls/9/comments"}},
		{"pipeline", evt(GitLab, "pipeline"), `{"object_attributes":{"sha":"deadbeef","ref":"x"}}`, []string{"pulls/9/ci"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := keyStrings(ResourceKeys(c.ev, []byte(c.body), resolve))
			if !equalStrings(got, c.want) {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}
}

// TestIssueSnapshotFromWebhook covers the helper daemon MarkDirtyFromWebhook
// uses to compare a delivery against the mirror row for state-based self-echo
// suppression (#810). Ok=true is reserved for parseable "issues" (GitHub /
// Gitea) or "issue" (GitLab) deliveries carrying at least an issue number and
// a state; every other shape (missing state, PR sub-form, malformed body,
// other event types) must return ok=false so the caller falls back to
// MarkDirty rather than guess.
func TestIssueSnapshotFromWebhook(t *testing.T) {
	updated := "2026-07-13T09:18:24Z"
	updatedT, _ := time.Parse(time.RFC3339, updated)
	cases := []struct {
		name       string
		ev         Event
		body       string
		wantOK     bool
		wantNumber int
		wantState  string
		wantLabels []string
		wantTitle  string
		wantBody   string
		wantTime   time.Time
	}{
		{
			name:   "github issues labeled",
			ev:     evt(GitHub, "issues"),
			body:   `{"action":"labeled","issue":{"number":807,"title":"t","body":"b","state":"open","updated_at":"` + updated + `","labels":[{"name":"loop/code"},{"name":"automerge"}]}}`,
			wantOK: true, wantNumber: 807, wantState: "open",
			wantLabels: []string{"loop/code", "automerge"},
			wantTitle:  "t", wantBody: "b", wantTime: updatedT,
		},
		{
			name:   "gitea shares the github envelope shape",
			ev:     evt(Gitea, "issues"),
			body:   `{"action":"labeled","issue":{"number":9,"state":"open","labels":[{"name":"loop/code"}]}}`,
			wantOK: true, wantNumber: 9, wantState: "open",
			wantLabels: []string{"loop/code"},
		},
		{
			name:   "gitlab issue update translates state",
			ev:     evt(GitLab, "issue"),
			body:   `{"object_attributes":{"iid":12,"action":"update","state":"opened","title":"t","description":"b","updated_at":"` + updated + `"},"labels":[{"title":"loop/code"}]}`,
			wantOK: true, wantNumber: 12, wantState: "open",
			wantLabels: []string{"loop/code"},
			wantTitle:  "t", wantBody: "b", wantTime: updatedT,
		},
		{
			name:   "github PR-as-issue sub-form dropped",
			ev:     evt(GitHub, "issues"),
			body:   `{"action":"labeled","issue":{"number":7,"state":"open","pull_request":{}}}`,
			wantOK: false,
		},
		{
			name:   "github missing state falls back to mark dirty",
			ev:     evt(GitHub, "issues"),
			body:   `{"action":"labeled","issue":{"number":8,"labels":[{"name":"loop/code"}]}}`,
			wantOK: false,
		},
		{
			name:   "gitlab unknown state falls back to mark dirty",
			ev:     evt(GitLab, "issue"),
			body:   `{"object_attributes":{"iid":12,"action":"update","state":"locked"}}`,
			wantOK: false,
		},
		{
			name:   "wrong event type",
			ev:     evt(GitHub, "issue_comment"),
			body:   `{"issue":{"number":1,"state":"open"}}`,
			wantOK: false,
		},
		{
			name:   "empty body",
			ev:     evt(GitHub, "issues"),
			body:   ``,
			wantOK: false,
		},
		{
			name:   "malformed body",
			ev:     evt(GitHub, "issues"),
			body:   `{not-json`,
			wantOK: false,
		},
		{
			name:   "irrelevant event short-circuits",
			ev:     Event{Provider: GitHub, Name: "issues"},
			body:   `{"issue":{"number":1,"state":"open"}}`,
			wantOK: false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			snap, ok := IssueSnapshotFromWebhook(c.ev, []byte(c.body))
			if ok != c.wantOK {
				t.Fatalf("ok = %v, want %v (snap=%+v)", ok, c.wantOK, snap)
			}
			if !ok {
				return
			}
			if snap.Number != c.wantNumber {
				t.Errorf("Number = %d, want %d", snap.Number, c.wantNumber)
			}
			if snap.State != c.wantState {
				t.Errorf("State = %q, want %q", snap.State, c.wantState)
			}
			if c.wantTitle != "" && snap.Title != c.wantTitle {
				t.Errorf("Title = %q, want %q", snap.Title, c.wantTitle)
			}
			if c.wantBody != "" && snap.Body != c.wantBody {
				t.Errorf("Body = %q, want %q", snap.Body, c.wantBody)
			}
			if !equalStrings(snap.Labels, c.wantLabels) {
				t.Errorf("Labels = %v, want %v", snap.Labels, c.wantLabels)
			}
			if !c.wantTime.IsZero() && !snap.UpdatedAt.Equal(c.wantTime) {
				t.Errorf("UpdatedAt = %v, want %v", snap.UpdatedAt, c.wantTime)
			}
		})
	}
}

func TestResourceKeysMalformedAndIrrelevant(t *testing.T) {
	// Malformed body yields no key and no panic.
	if got := ResourceKeys(evt(GitHub, "issues"), []byte(`{not json`), nil); got != nil {
		t.Fatalf("malformed body: got %v, want nil", got)
	}
	// Irrelevant / ping events yield nil.
	if got := ResourceKeys(Event{Provider: GitHub, Name: "push"}, []byte(`{}`), nil); got != nil {
		t.Fatalf("irrelevant event: got %v, want nil", got)
	}
	// CI event with a nil resolver drops the hint.
	if got := ResourceKeys(evt(GitHub, "status"), []byte(`{"sha":"x"}`), nil); got != nil {
		t.Fatalf("nil resolver: got %v, want nil", got)
	}
}

// TestIssueOpenedNumber covers the helper the webhook handler uses to
// recognise issues/opened deliveries (#539). Only the exact (event, action)
// combinations the issue acknowledgement flow cares about must return a
// non-zero number — every other shape must report ok=false so the caller
// stays on the regular tick path.
func TestIssueOpenedNumber(t *testing.T) {
	cases := []struct {
		name    string
		ev      Event
		body    string
		wantNum int
		wantOK  bool
	}{
		{
			name:    "github issues opened",
			ev:      evt(GitHub, "issues"),
			body:    `{"action":"opened","issue":{"number":142}}`,
			wantNum: 142, wantOK: true,
		},
		{
			name:    "gitea issues opened",
			ev:      evt(Gitea, "issues"),
			body:    `{"action":"opened","issue":{"number":17}}`,
			wantNum: 17, wantOK: true,
		},
		{
			name:    "gitlab issue open",
			ev:      evt(GitLab, "issue"),
			body:    `{"object_attributes":{"iid":12,"action":"open"}}`,
			wantNum: 12, wantOK: true,
		},
		{
			name:   "github issues edited is not opened",
			ev:     evt(GitHub, "issues"),
			body:   `{"action":"edited","issue":{"number":142}}`,
			wantOK: false,
		},
		{
			name:   "github issues labeled is not opened",
			ev:     evt(GitHub, "issues"),
			body:   `{"action":"labeled","issue":{"number":142}}`,
			wantOK: false,
		},
		{
			name:   "github issues closed is not opened",
			ev:     evt(GitHub, "issues"),
			body:   `{"action":"closed","issue":{"number":142}}`,
			wantOK: false,
		},
		{
			name:   "github PR-as-issue sub-form dropped",
			ev:     evt(GitHub, "issues"),
			body:   `{"action":"opened","issue":{"number":142,"pull_request":{}}}`,
			wantOK: false,
		},
		{
			name:   "github other event ignored",
			ev:     evt(GitHub, "pull_request"),
			body:   `{"action":"opened","pull_request":{"number":42}}`,
			wantOK: false,
		},
		{
			name:   "gitlab issue update is not open",
			ev:     evt(GitLab, "issue"),
			body:   `{"object_attributes":{"iid":12,"action":"update"}}`,
			wantOK: false,
		},
		{
			name:   "gitlab issue reopen is not open",
			ev:     evt(GitLab, "issue"),
			body:   `{"object_attributes":{"iid":12,"action":"reopen"}}`,
			wantOK: false,
		},
		{
			name:   "irrelevant event short-circuits",
			ev:     Event{Provider: GitHub, Name: "issues"},
			body:   `{"action":"opened","issue":{"number":1}}`,
			wantOK: false,
		},
		{
			name:   "ping does not match",
			ev:     Event{Provider: GitHub, Name: EventPing},
			body:   `{"action":"opened","issue":{"number":1}}`,
			wantOK: false,
		},
		{
			name:   "malformed body refused",
			ev:     evt(GitHub, "issues"),
			body:   `{not-json`,
			wantOK: false,
		},
		{
			name:   "empty body refused",
			ev:     evt(GitHub, "issues"),
			body:   ``,
			wantOK: false,
		},
		{
			name:   "missing issue number refused",
			ev:     evt(GitHub, "issues"),
			body:   `{"action":"opened"}`,
			wantOK: false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			n, ok := IssueOpenedNumber(c.ev, []byte(c.body))
			if ok != c.wantOK {
				t.Fatalf("ok = %v, want %v (n=%d)", ok, c.wantOK, n)
			}
			if ok && n != c.wantNum {
				t.Errorf("number = %d, want %d", n, c.wantNum)
			}
		})
	}
}

// TestIssueWebhook covers the helper the webhook handler uses to extract a
// stub-able issue identity from a delivery (#552). It must fire for the
// three lifecycle actions that introduce a new visible issue (opened,
// labeled, reopened) and skip everything else (other actions, other event
// types, PR sub-form).
func TestIssueWebhook(t *testing.T) {
	cases := []struct {
		name       string
		ev         Event
		body       string
		wantOK     bool
		wantNum    int
		wantAction string
		wantLabels []string
		wantTitle  string
	}{
		{
			name:   "github issues opened",
			ev:     evt(GitHub, "issues"),
			body:   `{"action":"opened","issue":{"number":17,"title":"hi","labels":[{"name":"loop/plan"},{"name":"bug"}]}}`,
			wantOK: true, wantNum: 17, wantAction: "opened",
			wantTitle: "hi", wantLabels: []string{"loop/plan", "bug"},
		},
		{
			name:   "github issues labeled",
			ev:     evt(GitHub, "issues"),
			body:   `{"action":"labeled","issue":{"number":4,"labels":[{"name":"loop/code"}]}}`,
			wantOK: true, wantNum: 4, wantAction: "labeled",
			wantLabels: []string{"loop/code"},
		},
		{
			name:   "github issues reopened",
			ev:     evt(GitHub, "issues"),
			body:   `{"action":"reopened","issue":{"number":9}}`,
			wantOK: true, wantNum: 9, wantAction: "reopened", wantLabels: []string{},
		},
		{
			name:   "github issues edited skipped",
			ev:     evt(GitHub, "issues"),
			body:   `{"action":"edited","issue":{"number":12}}`,
			wantOK: false,
		},
		{
			name:   "github issues opened with PR sub-form skipped",
			ev:     evt(GitHub, "issues"),
			body:   `{"action":"opened","issue":{"number":7,"pull_request":{}}}`,
			wantOK: false,
		},
		{
			name:   "github pull_request opened skipped",
			ev:     evt(GitHub, "pull_request"),
			body:   `{"action":"opened","pull_request":{"number":3}}`,
			wantOK: false,
		},
		{
			name:   "gitlab issue open",
			ev:     evt(GitLab, "issue"),
			body:   `{"object_attributes":{"iid":21,"title":"gl","action":"open"},"labels":[{"title":"loop/plan"}]}`,
			wantOK: true, wantNum: 21, wantAction: "open",
			wantTitle: "gl", wantLabels: []string{"loop/plan"},
		},
		{
			name:   "gitlab issue close skipped",
			ev:     evt(GitLab, "issue"),
			body:   `{"object_attributes":{"iid":21,"action":"close"}}`,
			wantOK: false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			info, ok := IssueWebhook(c.ev, []byte(c.body))
			if ok != c.wantOK {
				t.Fatalf("ok = %v, want %v (info=%+v)", ok, c.wantOK, info)
			}
			if !ok {
				return
			}
			if info.Number != c.wantNum {
				t.Errorf("Number = %d, want %d", info.Number, c.wantNum)
			}
			if info.Action != c.wantAction {
				t.Errorf("Action = %q, want %q", info.Action, c.wantAction)
			}
			if c.wantTitle != "" && info.Title != c.wantTitle {
				t.Errorf("Title = %q, want %q", info.Title, c.wantTitle)
			}
			if !equalStrings(info.Labels, c.wantLabels) {
				t.Errorf("Labels = %v, want %v", info.Labels, c.wantLabels)
			}
		})
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestWebhookHint covers the helper that turns a verified webhook envelope
// into a (loop, issue|PR) hint the daemon feeds to tickHints (issue #556).
// At most one of Issue / PR is populated per event; ok=false means the caller
// falls back to a broad wake.
func TestWebhookHint(t *testing.T) {
	resolve := func(sha, branch string) (int, bool) {
		if sha == "abc123" || branch == "feature" {
			return 77, true
		}
		return 0, false
	}
	cases := []struct {
		name      string
		ev        Event
		body      string
		resolve   PRResolver
		wantOK    bool
		wantIssue int
		wantPR    int
	}{
		{
			name:   "github issues",
			ev:     evt(GitHub, "issues"),
			body:   `{"action":"labeled","issue":{"number":142}}`,
			wantOK: true, wantIssue: 142,
		},
		{
			name:   "github issue_comment on issue",
			ev:     evt(GitHub, "issue_comment"),
			body:   `{"issue":{"number":142}}`,
			wantOK: true, wantIssue: 142,
		},
		{
			name:   "github issue_comment on PR",
			ev:     evt(GitHub, "issue_comment"),
			body:   `{"issue":{"number":77,"pull_request":{}}}`,
			wantOK: true, wantPR: 77,
		},
		{
			name:   "github pull_request",
			ev:     evt(GitHub, "pull_request"),
			body:   `{"pull_request":{"number":77,"head":{"sha":"abc","ref":"f"}}}`,
			wantOK: true, wantPR: 77,
		},
		{
			name:   "github pull_request_review (issue #1432)",
			ev:     evt(GitHub, "pull_request_review"),
			body:   `{"action":"submitted","review":{"id":1},"pull_request":{"number":77}}`,
			wantOK: true, wantPR: 77,
		},
		{
			name:   "github pull_request_review_comment (issue #1432)",
			ev:     evt(GitHub, "pull_request_review_comment"),
			body:   `{"action":"created","comment":{"id":1},"pull_request":{"number":77}}`,
			wantOK: true, wantPR: 77,
		},
		{
			name:   "github check_run with pull_requests[]",
			ev:     evt(GitHub, "check_run"),
			body:   `{"check_run":{"head_sha":"zzz","pull_requests":[{"number":12}]}}`,
			wantOK: true, wantPR: 12,
		},
		{
			name:    "github check_run via SHA resolver",
			ev:      evt(GitHub, "check_run"),
			body:    `{"check_run":{"head_sha":"abc123"}}`,
			resolve: resolve, wantOK: true, wantPR: 77,
		},
		{
			name:   "github check_suite with pull_requests[]",
			ev:     evt(GitHub, "check_suite"),
			body:   `{"check_suite":{"head_sha":"zzz","pull_requests":[{"number":3}]}}`,
			wantOK: true, wantPR: 3,
		},
		{
			name:   "github workflow_run with pull_requests[]",
			ev:     evt(GitHub, "workflow_run"),
			body:   `{"workflow_run":{"head_sha":"zzz","pull_requests":[{"number":21}]}}`,
			wantOK: true, wantPR: 21,
		},
		{
			name:    "github workflow_run via branch resolver",
			ev:      evt(GitHub, "workflow_run"),
			body:    `{"workflow_run":{"head_sha":"x","head_branch":"feature"}}`,
			resolve: resolve, wantOK: true, wantPR: 77,
		},
		{
			name:    "github status no PR found",
			ev:      evt(GitHub, "status"),
			body:    `{"sha":"nope","branches":[{"name":"x"}]}`,
			resolve: resolve, wantOK: false,
		},
		{
			name:   "github issues opened with PR sub-form -> PR hint",
			ev:     evt(GitHub, "issues"),
			body:   `{"action":"opened","issue":{"number":7,"pull_request":{}}}`,
			wantOK: true, wantPR: 7,
		},
		{
			name:   "gitlab issue open",
			ev:     evt(GitLab, "issue"),
			body:   `{"object_attributes":{"iid":12,"action":"open"}}`,
			wantOK: true, wantIssue: 12,
		},
		{
			name:   "gitlab merge_request",
			ev:     evt(GitLab, "merge_request"),
			body:   `{"object_attributes":{"iid":9}}`,
			wantOK: true, wantPR: 9,
		},
		{
			name:   "gitlab note on MR",
			ev:     evt(GitLab, "note"),
			body:   `{"object_attributes":{"noteable_type":"MergeRequest"},"merge_request":{"iid":9}}`,
			wantOK: true, wantPR: 9,
		},
		{
			name:   "gitlab note on issue",
			ev:     evt(GitLab, "note"),
			body:   `{"object_attributes":{"noteable_type":"Issue"},"issue":{"iid":12}}`,
			wantOK: true, wantIssue: 12,
		},
		{
			name: "irrelevant event",
			ev:   Event{Provider: GitHub, Name: "push"},
			body: `{}`, wantOK: false,
		},
		{
			name: "empty body",
			ev:   evt(GitHub, "issues"),
			body: ``, wantOK: false,
		},
		{
			name: "malformed body",
			ev:   evt(GitHub, "issues"),
			body: `{not-json`, wantOK: false,
		},
		{
			name: "github issues missing number",
			ev:   evt(GitHub, "issues"),
			body: `{"action":"opened"}`, wantOK: false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, ok := WebhookHint(c.ev, []byte(c.body), c.resolve)
			if ok != c.wantOK {
				t.Fatalf("ok = %v, want %v (hint=%+v)", ok, c.wantOK, h)
			}
			if !ok {
				return
			}
			if h.Issue != c.wantIssue {
				t.Errorf("Issue = %d, want %d", h.Issue, c.wantIssue)
			}
			if h.PR != c.wantPR {
				t.Errorf("PR = %d, want %d", h.PR, c.wantPR)
			}
		})
	}
}
