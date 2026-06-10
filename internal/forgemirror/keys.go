package forgemirror

import "fmt"

// ResourceKey is the stable string identity of one mirrored resource. The same
// key string is referenced in four places — webhook extraction, dirty_queue,
// forge_etags and the read-freshness checks — so it is a distinct type with
// constructors rather than a bare string, to keep those uses from drifting.
//
// Canonical forms:
//
//	issues/{n}            an issue row
//	issues/{n}/comments   the comment list for an issue
//	pulls/{n}             a PR row
//	pulls/{n}/comments    the comment list for a PR
//	pulls/{n}/ci          the CI/workflow-run state for a PR's head
type ResourceKey string

// String returns the raw key string.
func (k ResourceKey) String() string { return string(k) }

// IssueKey returns the key for issue n.
func IssueKey(n int) ResourceKey { return ResourceKey(fmt.Sprintf("issues/%d", n)) }

// PRKey returns the key for pull request n.
func PRKey(n int) ResourceKey { return ResourceKey(fmt.Sprintf("pulls/%d", n)) }

// PRCIKey returns the key for the CI state of pull request n's head.
func PRCIKey(n int) ResourceKey { return ResourceKey(fmt.Sprintf("pulls/%d/ci", n)) }

// CommentsKey returns the comment-list key for a parent. kind is "issue" or
// "pr"; the issue/PR number is n.
func CommentsKey(kind string, n int) ResourceKey {
	prefix := "issues"
	if kind == "pr" {
		prefix = "pulls"
	}
	return ResourceKey(fmt.Sprintf("%s/%d/comments", prefix, n))
}
