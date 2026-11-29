package tracker

import (
	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/forgemirror"
)

// This file maps between the forge/tracker types and forgemirror's row types.
// forgemirror deliberately does not import tracker, so the mapping lives here.

func labelNames(labels []forges.Label) []string {
	out := make([]string, 0, len(labels))
	for _, l := range labels {
		out = append(out, l.Name)
	}
	return out
}

func forgeLabels(names []string) []forges.Label {
	out := make([]forges.Label, 0, len(names))
	for _, n := range names {
		out = append(out, forges.Label{Name: n})
	}
	return out
}

// issueRowFromForge converts a forge issue into a mirror row. updated_at carries
// the forge timestamp; fetched_at is stamped by the mirror on write.
func issueRowFromForge(i forges.Issue) forgemirror.IssueRow {
	return forgemirror.IssueRow{
		Number:    i.Number,
		Title:     i.Title,
		Body:      i.Body,
		State:     i.State,
		Author:    i.Author.Login,
		HTMLURL:   i.HTMLURL,
		Labels:    labelNames(i.Labels),
		UpdatedAt: i.UpdatedAt,
	}
}

// forgeIssueFromRow reconstructs the slice of a forge issue the loop reads
// (number, title, body, state, author, html_url, labels, updated_at).
func forgeIssueFromRow(r forgemirror.IssueRow) forges.Issue {
	return forges.Issue{
		Number:    r.Number,
		Title:     r.Title,
		Body:      r.Body,
		State:     r.State,
		Author:    forges.User{Login: r.Author},
		HTMLURL:   r.HTMLURL,
		Labels:    forgeLabels(r.Labels),
		UpdatedAt: r.UpdatedAt,
	}
}

// prRowFromDetail converts a PRDetail into a mirror row. HeadSHA is left empty
// because no caller resolves it before writing.
func prRowFromDetail(d *PRDetail) forgemirror.PRRow {
	return forgemirror.PRRow{
		Number:       d.Number,
		State:        d.State,
		Merged:       d.Merged,
		Mergeability: string(d.Mergeability),
		HeadBranch:   d.Head,
		HeadSHA:      "",
		BaseBranch:   d.Base,
		HTMLURL:      d.HTMLURL,
		Author:       d.Author,
		Labels:       d.Labels,
		UpdatedAt:    d.UpdatedAt,
	}
}

// prRowFromStatus converts a PRStatus into a mirror row. Unlike
// prRowFromDetail, this path has a head SHA in hand (the GraphQL batch
// returns headRefOid), so the row written to the mirror has a usable
// head_sha column for a later FindPRByBranchPrefix mirror hit.
func prRowFromStatus(s *PRStatus) forgemirror.PRRow {
	return forgemirror.PRRow{
		Number:       s.Number,
		State:        s.State,
		Merged:       s.Merged,
		Mergeability: string(s.Mergeability),
		HeadBranch:   s.Head,
		HeadSHA:      s.HeadSHA,
		BaseBranch:   s.Base,
		HTMLURL:      s.HTMLURL,
		Labels:       append([]string(nil), s.Labels...),
		UpdatedAt:    s.UpdatedAt,
	}
}

// prDetailFromRow reconstructs the PRDetail the auto-merge flow reads. An empty
// mergeability (a row seeded by FindPRByBranchPrefix / FetchPRsByLabel before
// any reconcile computed it) maps to MergeableUnknown — never the empty string,
// which the auto-merge switch would treat as a hard error.
func prDetailFromRow(r forgemirror.PRRow) *PRDetail {
	m := Mergeability(r.Mergeability)
	if m == "" {
		m = MergeableUnknown
	}
	return &PRDetail{
		Number:       r.Number,
		State:        r.State,
		Mergeability: m,
		Merged:       r.Merged,
		Head:         r.HeadBranch,
		Base:         r.BaseBranch,
		HTMLURL:      r.HTMLURL,
		Author:       r.Author,
		Labels:       append([]string(nil), r.Labels...),
		UpdatedAt:    r.UpdatedAt,
	}
}

func commentRowsFromForge(cs []forges.Comment) []forgemirror.CommentRow {
	out := make([]forgemirror.CommentRow, 0, len(cs))
	for _, c := range cs {
		out = append(out, forgemirror.CommentRow{
			ID:        c.ID,
			Author:    c.Author.Login,
			Body:      c.Body,
			CreatedAt: c.CreatedAt,
			UpdatedAt: c.UpdatedAt,
		})
	}
	return out
}

func forgeCommentsFromRows(rs []forgemirror.CommentRow) []forges.Comment {
	out := make([]forges.Comment, 0, len(rs))
	for _, r := range rs {
		out = append(out, forges.Comment{
			ID:        r.ID,
			Author:    forges.User{Login: r.Author},
			Body:      r.Body,
			CreatedAt: r.CreatedAt,
			UpdatedAt: r.UpdatedAt,
		})
	}
	return out
}

func labelEventRowsFromTracker(es []LabelEvent) []forgemirror.LabelEventRow {
	out := make([]forgemirror.LabelEventRow, 0, len(es))
	for _, e := range es {
		out = append(out, forgemirror.LabelEventRow{Name: e.Name, Action: e.Action, CreatedAt: e.CreatedAt})
	}
	return out
}

func trackerLabelEventsFromRows(rs []forgemirror.LabelEventRow) []LabelEvent {
	out := make([]LabelEvent, 0, len(rs))
	for _, r := range rs {
		out = append(out, LabelEvent{Name: r.Name, Action: r.Action, CreatedAt: r.CreatedAt})
	}
	return out
}
