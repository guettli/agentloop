package webhook

import (
	"encoding/json"

	"github.com/guettli/agentloop/internal/forgemirror"
)

// PRResolver maps a head SHA (and/or branch) reported by a CI webhook to the
// open PR number it belongs to. It is backed by the mirror's prs table. ok is
// false when no open PR matches, in which case the CI hint is dropped (there is
// nothing to mirror — e.g. a push to a branch with no PR).
type PRResolver func(sha, branch string) (number int, ok bool)

// ResourceKeys extracts the identity of what changed from a verified webhook
// envelope and returns the mirror resource key(s) to mark dirty. It reads only
// identity fields (issue/PR number, head SHA, branch) — never full state — so a
// payload-shape surprise degrades to "no key found" rather than a corrupt row.
//
// CI events (check_run/check_suite/workflow_run/status/pipeline) carry only a
// head SHA/branch; resolve maps that to a PR number via the mirror. A nil
// resolver or a no-match drops the CI hint.
//
// The returned slice is nil for irrelevant events, pings, or unparseable
// bodies.
func ResourceKeys(ev Event, body []byte, resolve PRResolver) []forgemirror.ResourceKey {
	if !ev.Relevant || len(body) == 0 {
		return nil
	}
	switch ev.Provider {
	case GitLab:
		return gitlabKeys(ev.Name, body, resolve)
	default: // GitHub and Gitea/Forgejo share envelope shapes
		return githubKeys(ev.Name, body, resolve)
	}
}

// SenderLogin returns the account that authored the delivery — GitHub/Gitea's
// sender.login or GitLab's user.username. An empty string is returned when the
// payload does not name the sender, the event is irrelevant, the body is
// empty, or the body cannot be parsed. Callers use it to detect deliveries the
// loop itself triggered (issue #630) and skip a redundant reconcile-refetch of
// state the write-through path already applied to the mirror.
func SenderLogin(ev Event, body []byte) string {
	if !ev.Relevant || len(body) == 0 {
		return ""
	}
	switch ev.Provider {
	case GitLab:
		var e gitlabEnvelope
		if err := json.Unmarshal(body, &e); err != nil {
			return ""
		}
		return e.User.Username
	default: // GitHub and Gitea/Forgejo share envelope shapes
		var e githubEnvelope
		if err := json.Unmarshal(body, &e); err != nil {
			return ""
		}
		return e.Sender.Login
	}
}

// prRef is the small shape GitHub/Gitea use to carry a PR cross-reference on
// CI envelopes (check_run, check_suite, workflow_run all repeat the same
// pull_requests[].number list — only the number matters here).
type prRef struct {
	Number int `json:"number"`
}

// githubEnvelope is the subset of a GitHub/Gitea webhook body we read.
type githubEnvelope struct {
	// Action distinguishes the sub-events the forge multiplexes onto one
	// event header — e.g. "issues" carries action "opened" / "edited" /
	// "labeled" / "closed". IssueOpenedNumber reads this to recognise a
	// freshly-created issue (#539).
	Action string `json:"action"`
	// Sender is the account that triggered the delivery. SenderLogin reads
	// this to let the daemon skip a reconcile-refetch for a change the loop
	// itself just made (issue #630).
	Sender struct {
		Login string `json:"login"`
	} `json:"sender"`
	Issue *struct {
		Number      int       `json:"number"`
		Title       string    `json:"title"`
		PullRequest *struct{} `json:"pull_request"` // present iff the issue is a PR
		Labels      []struct {
			Name string `json:"name"`
		} `json:"labels"`
	} `json:"issue"`
	PullRequest *struct {
		Number int `json:"number"`
		Head   struct {
			SHA string `json:"sha"`
			Ref string `json:"ref"`
		} `json:"head"`
	} `json:"pull_request"`
	CheckRun *struct {
		HeadSHA      string  `json:"head_sha"`
		PullRequests []prRef `json:"pull_requests"`
		CheckSuite   struct {
			HeadSHA      string  `json:"head_sha"`
			HeadBranch   string  `json:"head_branch"`
			PullRequests []prRef `json:"pull_requests"`
		} `json:"check_suite"`
	} `json:"check_run"`
	CheckSuite *struct {
		HeadSHA      string  `json:"head_sha"`
		HeadBranch   string  `json:"head_branch"`
		PullRequests []prRef `json:"pull_requests"`
	} `json:"check_suite"`
	WorkflowRun *struct {
		HeadSHA      string  `json:"head_sha"`
		HeadBranch   string  `json:"head_branch"`
		PullRequests []prRef `json:"pull_requests"`
	} `json:"workflow_run"`
	// status event: top-level sha + branches[].name
	SHA      string `json:"sha"`
	Branches []struct {
		Name string `json:"name"`
	} `json:"branches"`
}

func githubKeys(name string, body []byte, resolve PRResolver) []forgemirror.ResourceKey {
	var e githubEnvelope
	if err := json.Unmarshal(body, &e); err != nil {
		return nil
	}
	switch name {
	case "issues":
		if e.Issue != nil && e.Issue.Number > 0 {
			return []forgemirror.ResourceKey{forgemirror.IssueKey(e.Issue.Number)}
		}
	case "issue_comment":
		if e.Issue != nil && e.Issue.Number > 0 {
			kind := "issue"
			if e.Issue.PullRequest != nil {
				kind = "pr"
			}
			return []forgemirror.ResourceKey{forgemirror.CommentsKey(kind, e.Issue.Number)}
		}
	case "pull_request":
		if e.PullRequest != nil && e.PullRequest.Number > 0 {
			return []forgemirror.ResourceKey{forgemirror.PRKey(e.PullRequest.Number)}
		}
	case "check_run":
		if e.CheckRun != nil {
			sha := firstNonEmpty(e.CheckRun.HeadSHA, e.CheckRun.CheckSuite.HeadSHA)
			return ciKeys(sha, e.CheckRun.CheckSuite.HeadBranch, resolve)
		}
	case "check_suite":
		if e.CheckSuite != nil {
			return ciKeys(e.CheckSuite.HeadSHA, e.CheckSuite.HeadBranch, resolve)
		}
	case "workflow_run":
		if e.WorkflowRun != nil {
			return ciKeys(e.WorkflowRun.HeadSHA, e.WorkflowRun.HeadBranch, resolve)
		}
	case "status":
		branch := ""
		if len(e.Branches) > 0 {
			branch = e.Branches[0].Name
		}
		return ciKeys(e.SHA, branch, resolve)
	}
	return nil
}

// gitlabEnvelope is the subset of a GitLab webhook body we read.
type gitlabEnvelope struct {
	ObjectAttributes *struct {
		IID          int    `json:"iid"`
		Title        string `json:"title"`
		SHA          string `json:"sha"`
		Ref          string `json:"ref"`
		NoteableType string `json:"noteable_type"` // "Issue" | "MergeRequest" for notes
		// Action distinguishes the sub-events on the "issue" hook ("open" /
		// "update" / "close" / "reopen"). Used by IssueOpenedNumber to
		// recognise a freshly-created issue (#539).
		Action string `json:"action"`
	} `json:"object_attributes"`
	Issue *struct {
		IID int `json:"iid"`
	} `json:"issue"`
	MergeRequest *struct {
		IID int `json:"iid"`
	} `json:"merge_request"`
	Labels []struct {
		Title string `json:"title"`
	} `json:"labels"`
	// User is the actor GitLab reports for the delivery. SenderLogin reads
	// it to give daemon markDirty the same "authored by the bot itself"
	// signal GitHub/Gitea carry in sender.login (issue #630).
	User struct {
		Username string `json:"username"`
	} `json:"user"`
}

func gitlabKeys(name string, body []byte, resolve PRResolver) []forgemirror.ResourceKey {
	var e gitlabEnvelope
	if err := json.Unmarshal(body, &e); err != nil {
		return nil
	}
	switch name {
	case "issue":
		if e.ObjectAttributes != nil && e.ObjectAttributes.IID > 0 {
			return []forgemirror.ResourceKey{forgemirror.IssueKey(e.ObjectAttributes.IID)}
		}
	case "merge_request":
		if e.ObjectAttributes != nil && e.ObjectAttributes.IID > 0 {
			return []forgemirror.ResourceKey{forgemirror.PRKey(e.ObjectAttributes.IID)}
		}
	case "note":
		if e.ObjectAttributes == nil {
			return nil
		}
		if e.ObjectAttributes.NoteableType == "MergeRequest" && e.MergeRequest != nil && e.MergeRequest.IID > 0 {
			return []forgemirror.ResourceKey{forgemirror.CommentsKey("pr", e.MergeRequest.IID)}
		}
		if e.Issue != nil && e.Issue.IID > 0 {
			return []forgemirror.ResourceKey{forgemirror.CommentsKey("issue", e.Issue.IID)}
		}
	case "pipeline":
		if e.ObjectAttributes != nil {
			return ciKeys(e.ObjectAttributes.SHA, e.ObjectAttributes.Ref, resolve)
		}
	}
	return nil
}

// ciKeys resolves a head SHA/branch to a PR and returns its CI key, or nil when
// the SHA cannot be mapped to an open PR.
func ciKeys(sha, branch string, resolve PRResolver) []forgemirror.ResourceKey {
	if resolve == nil || (sha == "" && branch == "") {
		return nil
	}
	n, ok := resolve(sha, branch)
	if !ok {
		return nil
	}
	return []forgemirror.ResourceKey{forgemirror.PRCIKey(n)}
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// IssueWebhookInfo carries the per-issue identity the webhook layer can hand
// to a downstream "I have seen this issue exist" recorder. It is populated
// only for the issue lifecycle actions that should make the Web UI's loop
// page show the issue immediately even when the forge API is rate-limited
// (#552): an issue created, reopened, or freshly labelled. Number is always
// >0 when ok; Title and Labels may be empty when the payload omits them.
type IssueWebhookInfo struct {
	// Action is the verbatim webhook action, normalised across forges. One
	// of "opened", "reopened", or "labeled" — the only actions for which the
	// helper returns ok=true.
	Action string
	Number int
	Title  string
	Labels []string
}

// IssueWebhook classifies an incoming issue-event delivery for the stub-
// adoption path (#552). Returns ok=true with the issue's identity when the
// delivery is one of:
//   - GitHub/Gitea "issues" event with action opened / reopened / labeled
//   - GitLab "issue" event with action open / reopen / update (carrying labels)
//
// The PR sub-form of GitHub's "issues" event is dropped (issue.pull_request
// is present iff the underlying issue is actually a PR). Other event types,
// other actions, unparseable bodies, or missing issue numbers return ok=false
// so the caller skips the stub write.
func IssueWebhook(ev Event, body []byte) (IssueWebhookInfo, bool) {
	if !ev.Relevant || len(body) == 0 {
		return IssueWebhookInfo{}, false
	}
	switch ev.Provider {
	case GitLab:
		if ev.Name != "issue" {
			return IssueWebhookInfo{}, false
		}
		var e gitlabEnvelope
		if err := json.Unmarshal(body, &e); err != nil {
			return IssueWebhookInfo{}, false
		}
		if e.ObjectAttributes == nil || e.ObjectAttributes.IID <= 0 {
			return IssueWebhookInfo{}, false
		}
		switch e.ObjectAttributes.Action {
		case "open", "reopen", "update":
		default:
			return IssueWebhookInfo{}, false
		}
		labels := make([]string, 0, len(e.Labels))
		for _, l := range e.Labels {
			if l.Title != "" {
				labels = append(labels, l.Title)
			}
		}
		return IssueWebhookInfo{
			Action: e.ObjectAttributes.Action,
			Number: e.ObjectAttributes.IID,
			Title:  e.ObjectAttributes.Title,
			Labels: labels,
		}, true
	default: // GitHub and Gitea/Forgejo share envelope shapes
		if ev.Name != "issues" {
			return IssueWebhookInfo{}, false
		}
		var e githubEnvelope
		if err := json.Unmarshal(body, &e); err != nil {
			return IssueWebhookInfo{}, false
		}
		switch e.Action {
		case "opened", "reopened", "labeled":
		default:
			return IssueWebhookInfo{}, false
		}
		if e.Issue == nil || e.Issue.Number <= 0 || e.Issue.PullRequest != nil {
			return IssueWebhookInfo{}, false
		}
		labels := make([]string, 0, len(e.Issue.Labels))
		for _, l := range e.Issue.Labels {
			if l.Name != "" {
				labels = append(labels, l.Name)
			}
		}
		return IssueWebhookInfo{
			Action: e.Action,
			Number: e.Issue.Number,
			Title:  e.Issue.Title,
			Labels: labels,
		}, true
	}
}

// Hint identifies the issue and/or PR a webhook delivery is about, so the
// daemon can wake just the affected loop and prioritise the affected work on
// the next tick instead of running every per-loop poll (issue #556).
//
// At most one of Issue / PR is set per event:
//
//   - issues / issue_comment (on an issue) / GitLab issue / note-on-issue
//     populate Issue.
//   - pull_request / merge_request / issue_comment on a PR / note-on-MR
//     populate PR.
//   - check_run / check_suite / workflow_run / status / pipeline populate PR
//     when the payload carries a pull_requests[] cross-reference or when the
//     supplied PRResolver maps the head SHA/branch to an open PR. Otherwise
//     the helper returns ok=false and the caller falls back to a broad wake.
//
// ok is false for irrelevant events, pings, unparseable bodies, and payloads
// that simply don't name an issue/PR — in every case the caller should still
// wake the loop, just without a targeted hint.
type Hint struct {
	Issue int
	PR    int
}

// WebhookHint extracts the (issue, pr) hint from a verified webhook envelope.
// See Hint for the per-event mapping. The implementation reads only identity
// fields, so a payload-shape surprise degrades to ok=false rather than panic.
func WebhookHint(ev Event, body []byte, resolve PRResolver) (Hint, bool) {
	if !ev.Relevant || len(body) == 0 {
		return Hint{}, false
	}
	switch ev.Provider {
	case GitLab:
		return gitlabHint(ev.Name, body, resolve)
	default: // GitHub and Gitea/Forgejo share envelope shapes
		return githubHint(ev.Name, body, resolve)
	}
}

func githubHint(name string, body []byte, resolve PRResolver) (Hint, bool) {
	var e githubEnvelope
	if err := json.Unmarshal(body, &e); err != nil {
		return Hint{}, false
	}
	switch name {
	case "issues":
		if e.Issue == nil || e.Issue.Number <= 0 {
			return Hint{}, false
		}
		// GitHub multiplexes PR openings onto the "issues" event with an
		// issue.pull_request sub-object. Route those to PR so the per-PR
		// polls pick them up.
		if e.Issue.PullRequest != nil {
			return Hint{PR: e.Issue.Number}, true
		}
		return Hint{Issue: e.Issue.Number}, true
	case "issue_comment":
		if e.Issue == nil || e.Issue.Number <= 0 {
			return Hint{}, false
		}
		if e.Issue.PullRequest != nil {
			return Hint{PR: e.Issue.Number}, true
		}
		return Hint{Issue: e.Issue.Number}, true
	case "pull_request":
		if e.PullRequest == nil || e.PullRequest.Number <= 0 {
			return Hint{}, false
		}
		return Hint{PR: e.PullRequest.Number}, true
	case "check_run":
		if e.CheckRun == nil {
			return Hint{}, false
		}
		if n := firstPR(e.CheckRun.PullRequests, e.CheckRun.CheckSuite.PullRequests); n > 0 {
			return Hint{PR: n}, true
		}
		sha := firstNonEmpty(e.CheckRun.HeadSHA, e.CheckRun.CheckSuite.HeadSHA)
		return ciHint(sha, e.CheckRun.CheckSuite.HeadBranch, resolve)
	case "check_suite":
		if e.CheckSuite == nil {
			return Hint{}, false
		}
		if n := firstPR(e.CheckSuite.PullRequests); n > 0 {
			return Hint{PR: n}, true
		}
		return ciHint(e.CheckSuite.HeadSHA, e.CheckSuite.HeadBranch, resolve)
	case "workflow_run":
		if e.WorkflowRun == nil {
			return Hint{}, false
		}
		if n := firstPR(e.WorkflowRun.PullRequests); n > 0 {
			return Hint{PR: n}, true
		}
		return ciHint(e.WorkflowRun.HeadSHA, e.WorkflowRun.HeadBranch, resolve)
	case "status":
		branch := ""
		if len(e.Branches) > 0 {
			branch = e.Branches[0].Name
		}
		return ciHint(e.SHA, branch, resolve)
	}
	return Hint{}, false
}

func gitlabHint(name string, body []byte, resolve PRResolver) (Hint, bool) {
	var e gitlabEnvelope
	if err := json.Unmarshal(body, &e); err != nil {
		return Hint{}, false
	}
	switch name {
	case "issue":
		if e.ObjectAttributes == nil || e.ObjectAttributes.IID <= 0 {
			return Hint{}, false
		}
		return Hint{Issue: e.ObjectAttributes.IID}, true
	case "merge_request":
		if e.ObjectAttributes == nil || e.ObjectAttributes.IID <= 0 {
			return Hint{}, false
		}
		return Hint{PR: e.ObjectAttributes.IID}, true
	case "note":
		if e.ObjectAttributes == nil {
			return Hint{}, false
		}
		if e.ObjectAttributes.NoteableType == "MergeRequest" && e.MergeRequest != nil && e.MergeRequest.IID > 0 {
			return Hint{PR: e.MergeRequest.IID}, true
		}
		if e.Issue != nil && e.Issue.IID > 0 {
			return Hint{Issue: e.Issue.IID}, true
		}
	case "pipeline":
		if e.ObjectAttributes == nil {
			return Hint{}, false
		}
		return ciHint(e.ObjectAttributes.SHA, e.ObjectAttributes.Ref, resolve)
	}
	return Hint{}, false
}

// firstPR returns the first positive PR number across one or more
// pull_requests[] cross-reference lists, or 0 when none is set. CI envelopes
// sometimes repeat the list on a nested object, so the caller passes both
// candidates in priority order.
func firstPR(lists ...[]prRef) int {
	for _, list := range lists {
		for _, p := range list {
			if p.Number > 0 {
				return p.Number
			}
		}
	}
	return 0
}

// ciHint resolves a CI head SHA/branch to a PR via the supplied PRResolver. A
// nil resolver or a miss returns ok=false — the caller still wakes the loop
// but without a targeted hint.
func ciHint(sha, branch string, resolve PRResolver) (Hint, bool) {
	if resolve == nil || (sha == "" && branch == "") {
		return Hint{}, false
	}
	n, ok := resolve(sha, branch)
	if !ok || n <= 0 {
		return Hint{}, false
	}
	return Hint{PR: n}, true
}

// IssueOpenedNumber returns the freshly-opened issue's number when ev
// describes an issues/opened (or GitLab "issue"/"open") webhook delivery, so
// the caller can immediately acknowledge receipt on the issue body (#539).
// The returned ok is false for any other event/action combination, an
// unparseable body, or a payload missing the issue number — in which case
// the caller skips the ack and lets the regular tick handle the event.
//
// The PR sub-form of GitHub's "issues" event is also dropped: GitHub
// duplicates PR openings as "issues" deliveries with an `issue.pull_request`
// sub-object, but PRs are not the surface the reporter is reading.
func IssueOpenedNumber(ev Event, body []byte) (int, bool) {
	if !ev.Relevant || len(body) == 0 {
		return 0, false
	}
	switch ev.Provider {
	case GitLab:
		if ev.Name != "issue" {
			return 0, false
		}
		var e gitlabEnvelope
		if err := json.Unmarshal(body, &e); err != nil {
			return 0, false
		}
		if e.ObjectAttributes == nil || e.ObjectAttributes.IID <= 0 {
			return 0, false
		}
		// GitLab issue-hook actions: "open" on first creation, "reopen"
		// on a state flip. Only the former is a fresh creation event.
		if e.ObjectAttributes.Action != "open" {
			return 0, false
		}
		return e.ObjectAttributes.IID, true
	default: // GitHub and Gitea/Forgejo share envelope shapes
		if ev.Name != "issues" {
			return 0, false
		}
		var e githubEnvelope
		if err := json.Unmarshal(body, &e); err != nil {
			return 0, false
		}
		if e.Action != "opened" {
			return 0, false
		}
		if e.Issue == nil || e.Issue.Number <= 0 {
			return 0, false
		}
		if e.Issue.PullRequest != nil {
			// GitHub multiplexes PR openings as "issues" deliveries with an
			// issue.pull_request sub-object. Skip: PRs are not the surface
			// the reporter is reading.
			return 0, false
		}
		return e.Issue.Number, true
	}
}
