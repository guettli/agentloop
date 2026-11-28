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

	// BodyPreview is the stored one-line reduction of Body. Read from the
	// column rather than recomputed, so the list path (GetIssueSummary) and the
	// detail path cannot drift if BodyPreview's rules ever change: the backfill
	// only fills EMPTY previews, so pre-existing rows would otherwise keep the
	// old string on one path and show the new one on the other.
	BodyPreview string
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
	// Author is the login that opened the PR; "" when not known yet (a row
	// written before schema v8, or by a source that does not carry it). A
	// reader deciding whether a PR may be mapped to an issue must treat "" as
	// unknown, never as allowed (guettli/agentloop#1596).
	Author    string
	Labels    []string
	UpdatedAt time.Time
	FetchedAt time.Time
	ETag      string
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

// tsLayout is a FIXED-WIDTH RFC3339 layout: always 9 fractional digits and a
// "Z" zone (we store UTC). Fixed width is essential — RFC3339Nano trims
// trailing zeros, which makes timestamps NOT lexicographically sortable as TEXT
// (e.g. "...00.5Z" < "...00Z"), and several queries compare/order the stored
// timestamp strings directly (dirty_queue due selection, the updated_at
// monotonic guard). A constant-width format keeps lexical order == chronological
// order.
const tsLayout = "2006-01-02T15:04:05.000000000Z07:00"

// rfc3339 formats t in the canonical, lexicographically-sortable text form
// stored in TEXT columns.
func rfc3339(t time.Time) string { return t.UTC().Format(tsLayout) }

// parseTime parses a stored timestamp. A zero/empty value parses to the zero
// Time so callers can treat "never" uniformly. It accepts any RFC3339 form so
// historical rows still read back.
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
