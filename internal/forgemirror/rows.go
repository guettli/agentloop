package forgemirror

import (
	"encoding/json"
	"time"
)

// The row types below are forgemirror's own representation of mirrored forge
// state. forgemirror deliberately does NOT import internal/tracker (tracker
// imports forgemirror, via CachedClient), so the mapping between forge/tracker
// types and these rows lives in the CachedClient, not here.

// IssueRow is one row of the issues table. FetchedAt is stamped by the mirror
// at write time and ignored on input.
type IssueRow struct {
	Number    int
	Title     string
	Body      string
	State     string // "open" | "closed"
	Author    string
	HTMLURL   string
	Labels    []string
	UpdatedAt time.Time
	FetchedAt time.Time
	ETag      string
}

// PRRow is one row of the prs table.
type PRRow struct {
	Number       int
	State        string // "open" | "closed" | "merged"
	Merged       bool
	Mergeability string // "unknown" | "yes" | "no"
	HeadBranch   string
	HeadSHA      string
	BaseBranch   string
	HTMLURL      string
	Labels       []string
	UpdatedAt    time.Time
	FetchedAt    time.Time
	ETag         string
}

// CommentRow is one row of the comments table.
type CommentRow struct {
	ID        int64
	Author    string
	Body      string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// LabelEventRow is one row of the label_events table.
type LabelEventRow struct {
	Name      string
	Action    string // "labeled" | "unlabeled"
	CreatedAt time.Time
}

// WorkflowRunRow is one row of the workflow_runs table.
type WorkflowRunRow struct {
	WorkflowID   int64
	WorkflowName string
	HeadSHA      string
	Branch       string
	RunID        int64
	Status       string // "queued" | "in_progress" | "completed"
	Conclusion   string // "" until completed
	HTMLURL      string
}

// rfc3339 formats t in the canonical text form stored in TEXT columns.
func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// parseTime parses a stored RFC3339 timestamp. A zero/empty value parses to the
// zero Time so callers can treat "never" uniformly.
func parseTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// marshalLabels renders a label-name slice as the JSON stored in labels_json.
// A nil slice is stored as "[]" so reads never see NULL.
func marshalLabels(labels []string) string {
	if labels == nil {
		labels = []string{}
	}
	b, err := json.Marshal(labels)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// unmarshalLabels parses a labels_json value back into a slice. A malformed or
// empty value yields an empty (non-nil) slice.
func unmarshalLabels(s string) []string {
	if s == "" {
		return []string{}
	}
	var out []string
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return []string{}
	}
	if out == nil {
		out = []string{}
	}
	return out
}
