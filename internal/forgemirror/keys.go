package forgemirror

import (
	"fmt"
	"strconv"
	"strings"
)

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

// LabelEventsKey returns the label-event-timeline key for issue n. Label events
// are mirrored lazily (only resolveMultiLoop consumes them), so they have their
// own key rather than riding every issue reconcile. See questions.md #6.
func LabelEventsKey(n int) ResourceKey { return ResourceKey(fmt.Sprintf("issues/%d/labelevents", n)) }

// keyKind classifies a parsed ResourceKey so the Reconciler can dispatch it to
// the right fetch method.
type keyKind int

const (
	kindUnknown keyKind = iota
	kindIssue
	kindPR
	kindPRCI
	kindIssueComments
	kindPRComments
	kindLabelEvents
)

// parseKey splits a resource key into its kind and number. ok is false for a
// malformed or unrecognised key.
func parseKey(k ResourceKey) (kind keyKind, n int, ok bool) {
	parts := strings.Split(k.String(), "/")
	if len(parts) < 2 {
		return kindUnknown, 0, false
	}
	num, err := strconv.Atoi(parts[1])
	if err != nil || num <= 0 {
		return kindUnknown, 0, false
	}
	switch parts[0] {
	case "issues":
		switch {
		case len(parts) == 2:
			return kindIssue, num, true
		case len(parts) == 3 && parts[2] == "comments":
			return kindIssueComments, num, true
		case len(parts) == 3 && parts[2] == "labelevents":
			return kindLabelEvents, num, true
		}
	case "pulls":
		switch {
		case len(parts) == 2:
			return kindPR, num, true
		case len(parts) == 3 && parts[2] == "comments":
			return kindPRComments, num, true
		case len(parts) == 3 && parts[2] == "ci":
			return kindPRCI, num, true
		}
	}
	return kindUnknown, 0, false
}
