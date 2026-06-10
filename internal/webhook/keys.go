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

// githubEnvelope is the subset of a GitHub/Gitea webhook body we read.
type githubEnvelope struct {
	Issue *struct {
		Number      int       `json:"number"`
		PullRequest *struct{} `json:"pull_request"` // present iff the issue is a PR
	} `json:"issue"`
	PullRequest *struct {
		Number int `json:"number"`
		Head   struct {
			SHA string `json:"sha"`
			Ref string `json:"ref"`
		} `json:"head"`
	} `json:"pull_request"`
	CheckRun *struct {
		HeadSHA    string `json:"head_sha"`
		CheckSuite struct {
			HeadSHA    string `json:"head_sha"`
			HeadBranch string `json:"head_branch"`
		} `json:"check_suite"`
	} `json:"check_run"`
	CheckSuite *struct {
		HeadSHA    string `json:"head_sha"`
		HeadBranch string `json:"head_branch"`
	} `json:"check_suite"`
	WorkflowRun *struct {
		HeadSHA    string `json:"head_sha"`
		HeadBranch string `json:"head_branch"`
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
		SHA          string `json:"sha"`
		Ref          string `json:"ref"`
		NoteableType string `json:"noteable_type"` // "Issue" | "MergeRequest" for notes
	} `json:"object_attributes"`
	Issue *struct {
		IID int `json:"iid"`
	} `json:"issue"`
	MergeRequest *struct {
		IID int `json:"iid"`
	} `json:"merge_request"`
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
