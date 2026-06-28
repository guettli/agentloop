package webhook

import (
	"testing"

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
