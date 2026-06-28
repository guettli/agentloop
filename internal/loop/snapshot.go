package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/tracker"
)

// snapshotFile is the per-issue meta file storing the issueSnapshot the most
// recent agent run started from. finishOne re-snapshots before transitioning
// to OutputLabel and routes the diff back to the agent when the user updated
// the issue mid-run (see maybeRedoForUpdate).
const snapshotFile = "snapshot.json"

// agentloopCommentPrefix marks comments agentloop posts itself (resume
// notes, restart notes, failure notes — every CreateComment body starts
// with it). Such comments must never count as a user update: the bot's own
// account may be on the allowlist, so without this filter each "resuming
// (attempt N/M)" note would itself read as a fresh issue change and
// re-trigger maybeRedoForUpdate, looping until MaxIssueUpdates is spent
// (see issue #128).
const agentloopCommentPrefix = "agentloop:"

// snapshotComment is the slice of a comment captured in an issueSnapshot:
// only what the diff needs. Comment IDs are intentionally omitted so the
// diff is stable across forge backends (each backend numbers comments
// differently).
type snapshotComment struct {
	Author string `json:"author"`
	Body   string `json:"body"`
}

// issueSnapshot is the title/body/comments triple captured at agent start
// time and re-captured before transitioning to OutputLabel. Only comments
// authored by an allowlisted user (Loop.Config.AllowedAuthors — humans and
// trusted automation accounts) are kept, so a random commenter cannot cause
// a diff that re-prompts the agent — the trust boundary is the issue-author
// allowlist, same as for selecting which issues are processed at all.
type issueSnapshot struct {
	Title    string            `json:"title"`
	Body     string            `json:"body"`
	Comments []snapshotComment `json:"comments"`
}

// captureSnapshot fetches the issue's current comments, filters them to
// allowlisted authors and returns a snapshot combining the (already-fetched)
// title + body with those comments.
func captureSnapshot(ctx context.Context, t tracker.Tracker, issue forges.Issue, allowed []string) (issueSnapshot, error) {
	cs, err := t.ListIssueComments(ctx, issue.Number)
	if err != nil {
		return issueSnapshot{}, fmt.Errorf("list comments: %w", err)
	}
	return issueSnapshot{
		Title:    issue.Title,
		Body:     issue.Body,
		Comments: filterCommentsByAuthor(cs, allowed),
	}, nil
}

// filterCommentsByAuthor keeps only comments whose author is in allowed,
// preserving order. Used both at capture time (drop bots and strangers
// before persisting) and as the trust boundary for the diff check.
// agentloop's own automated comments are always dropped, even when the bot
// account is on the allowlist, so they cannot be mistaken for a user update.
func filterCommentsByAuthor(cs []forges.Comment, allowed []string) []snapshotComment {
	set := map[string]bool{}
	for _, u := range allowed {
		set[u] = true
	}
	out := make([]snapshotComment, 0, len(cs))
	for _, c := range cs {
		if !set[c.Author.Login] {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(c.Body), agentloopCommentPrefix) {
			continue // agentloop's own note, not a user update
		}
		out = append(out, snapshotComment{Author: c.Author.Login, Body: c.Body})
	}
	return out
}

// writeSnapshot persists snap as JSON under metaDir/snapshotFile.
func writeSnapshot(metaDir string, snap issueSnapshot) error {
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(metaDir, snapshotFile), data, 0o644)
}

// readSnapshot loads the persisted snapshot. The bool is false when no
// snapshot file exists (a legacy run started before this feature, or the
// snapshot capture failed at start time).
func readSnapshot(metaDir string) (issueSnapshot, bool, error) {
	data, err := os.ReadFile(filepath.Join(metaDir, snapshotFile))
	if errors.Is(err, fs.ErrNotExist) {
		return issueSnapshot{}, false, nil
	}
	if err != nil {
		return issueSnapshot{}, false, err
	}
	var snap issueSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return issueSnapshot{}, false, err
	}
	return snap, true, nil
}

// deleteSnapshot removes the snapshot file; missing is OK.
func deleteSnapshot(metaDir string) error {
	err := os.Remove(filepath.Join(metaDir, snapshotFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// cleanBody strips every agentloop-managed section from an issue body before
// the snapshot diff compares it, so bot-rewritten content never reads as a
// user edit. This covers all blocks in the "agentloop:" marker namespace —
// the plan, the ui-link, and the server-rendered timeline (which grows a row
// on every run) — plus any trailing legacy "Agentloop runs" summary content
// (still seen on issues written by older loop versions). Without the timeline
// being stripped, each finished run saw a "body changed" diff and re-triggered
// the issue-updated resume loop until MaxIssueUpdates was spent, spamming the
// issue with "resuming (attempt N/M)" notes (issue #166).
func cleanBody(body string) string {
	body = stripManagedBlocks(body)

	if idx := strings.Index(body, summaryDelimiter); idx >= 0 {
		body = body[:idx]
	}

	return strings.TrimSpace(body)
}

// stripManagedBlocks removes every "<!-- agentloop:<name> -->" /
// "<!-- /agentloop:<name> -->" block from body. An unterminated block (an
// open tag with no matching close tag) drops everything from the open tag
// onward, matching the prior plan-only behaviour for a truncated block.
func stripManagedBlocks(body string) string {
	const openPrefix = "<!-- agentloop:"
	for {
		start := strings.Index(body, openPrefix)
		if start < 0 {
			break
		}
		nameEnd := strings.Index(body[start:], " -->")
		if nameEnd < 0 {
			body = body[:start] // malformed open tag: drop the rest
			break
		}
		marker := body[start+len("<!-- ") : start+nameEnd]
		closeTag := "<!-- /" + marker + " -->"
		rel := strings.Index(body[start:], closeTag)
		if rel < 0 {
			body = body[:start] // unterminated block: drop the rest
			break
		}
		end := start + rel + len(closeTag)
		body = body[:start] + body[end:]
	}
	return body
}

// diffSnapshot returns a human-readable summary of how curr differs from
// prev. Empty string means "no observable change" — the caller then knows
// the agent's answer is still based on the current issue state and can
// transition straight to OutputLabel.
func diffSnapshot(prev, curr issueSnapshot) string {
	var sections []string
	if prev.Title != curr.Title {
		sections = append(sections, fmt.Sprintf(
			"## Title changed\n\n### Before\n\n%s\n\n### After\n\n%s",
			prev.Title, curr.Title))
	}
	cleanedPrev := cleanBody(prev.Body)
	cleanedCurr := cleanBody(curr.Body)
	if cleanedPrev != cleanedCurr {
		sections = append(sections, fmt.Sprintf(
			"## Body changed\n\n### Before\n\n%s\n\n### After\n\n%s",
			cleanedPrev, cleanedCurr))
	}
	if cs := diffComments(prev.Comments, curr.Comments); cs != "" {
		sections = append(sections, "## Comments changed\n\n"+cs)
	}
	return strings.Join(sections, "\n\n---\n\n")
}

// diffComments compares two filtered comment lists by index. New comments
// at the tail (the typical case — a user adding a follow-up comment)
// appear as "added"; edits to an existing comment as "edited"; removed
// comments as "removed". Identity-by-index is sufficient because comments
// only ever grow at the tail in practice, and a reorder/insert is
// indistinguishable from "everything after the inserted entry was edited"
// at the level of the rendered diff — the agent treats both the same way.
func diffComments(prev, curr []snapshotComment) string {
	var entries []string
	n := len(prev)
	if len(curr) > n {
		n = len(curr)
	}
	for i := 0; i < n; i++ {
		switch {
		case i >= len(prev):
			entries = append(entries, fmt.Sprintf(
				"### New comment by @%s\n\n%s",
				curr[i].Author, curr[i].Body))
		case i >= len(curr):
			entries = append(entries, fmt.Sprintf(
				"### Comment by @%s was removed\n\n%s",
				prev[i].Author, prev[i].Body))
		case prev[i] != curr[i]:
			entries = append(entries, fmt.Sprintf(
				"### Comment by @%s was edited\n\n#### Before\n\n%s\n\n#### After\n\n%s",
				curr[i].Author, prev[i].Body, curr[i].Body))
		}
	}
	return strings.Join(entries, "\n\n")
}
