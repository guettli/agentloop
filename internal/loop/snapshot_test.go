package loop

import (
	"strings"
	"testing"

	forges "github.com/git-pkgs/forge"
)

func TestFilterCommentsByAuthorKeepsOnlyAllowlisted(t *testing.T) {
	cs := []forges.Comment{
		{Author: forges.User{Login: "guettli"}, Body: "first"},
		{Author: forges.User{Login: "stranger"}, Body: "drop me"},
		{Author: forges.User{Login: "bot"}, Body: "automated"},
		{Author: forges.User{Login: "guettli"}, Body: "second"},
	}
	got := filterCommentsByAuthor(cs, []string{"guettli"})
	want := []snapshotComment{
		{Author: "guettli", Body: "first"},
		{Author: "guettli", Body: "second"},
	}
	if len(got) != len(want) {
		t.Fatalf("filtered length = %d, want %d (%+v)", len(got), len(want), got)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Errorf("got[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// TestFilterCommentsByAuthorDropsAgentloopOwnComments guards against the
// endless loop in issue #128: even when the bot account is on the allowlist,
// agentloop's own automated notes must never be captured, otherwise each
// "resuming (attempt N/M)" note reads as a fresh user update and re-triggers
// maybeRedoForUpdate until MaxIssueUpdates is exhausted.
func TestFilterCommentsByAuthorDropsAgentloopOwnComments(t *testing.T) {
	cs := []forges.Comment{
		{Author: forges.User{Login: "guettlibot"}, Body: "real feedback"},
		{Author: forges.User{Login: "guettlibot"}, Body: "agentloop: the issue was updated while the agent was working; resuming acpx session to adapt (attempt 1/3)."},
		{Author: forges.User{Login: "guettlibot"}, Body: "  agentloop: previous agent process exited unexpectedly; resuming acpx session (restart 1/3)."},
	}
	got := filterCommentsByAuthor(cs, []string{"guettlibot"})
	want := []snapshotComment{
		{Author: "guettlibot", Body: "real feedback"},
	}
	if len(got) != len(want) {
		t.Fatalf("filtered length = %d, want %d (%+v)", len(got), len(want), got)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Errorf("got[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// A bot allowlist entry (Config.BotUsernames, surfaced via AllowedAuthors)
// must propagate into the snapshot filter so that comments authored by a
// trusted CI account count as real updates rather than being dropped as
// "strangers". Issue #297.
func TestFilterCommentsByAuthorIncludesBotAllowlist(t *testing.T) {
	cs := []forges.Comment{
		{Author: forges.User{Login: "guettli"}, Body: "human update"},
		{Author: forges.User{Login: "forgejo-actions"}, Body: "CI noticed a new failure"},
		{Author: forges.User{Login: "stranger"}, Body: "drop me"},
	}
	got := filterCommentsByAuthor(cs, []string{"guettli", "forgejo-actions"})
	want := []snapshotComment{
		{Author: "guettli", Body: "human update"},
		{Author: "forgejo-actions", Body: "CI noticed a new failure"},
	}
	if len(got) != len(want) {
		t.Fatalf("filtered length = %d, want %d (%+v)", len(got), len(want), got)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Errorf("got[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestDiffSnapshotEmptyWhenUnchanged(t *testing.T) {
	s := issueSnapshot{
		Title: "T", Body: "B",
		Comments: []snapshotComment{{Author: "u", Body: "c"}},
	}
	if d := diffSnapshot(s, s); d != "" {
		t.Errorf("identical snapshots should diff to empty, got %q", d)
	}
}

func TestDiffSnapshotDetectsBodyChange(t *testing.T) {
	prev := issueSnapshot{Title: "T", Body: "old body"}
	curr := issueSnapshot{Title: "T", Body: "new body"}
	d := diffSnapshot(prev, curr)
	for _, s := range []string{"Body changed", "old body", "new body"} {
		if !strings.Contains(d, s) {
			t.Errorf("diff missing %q, got:\n%s", s, d)
		}
	}
}

func TestDiffSnapshotDetectsTitleChange(t *testing.T) {
	prev := issueSnapshot{Title: "Old title", Body: "B"}
	curr := issueSnapshot{Title: "New title", Body: "B"}
	d := diffSnapshot(prev, curr)
	for _, s := range []string{"Title changed", "Old title", "New title"} {
		if !strings.Contains(d, s) {
			t.Errorf("diff missing %q, got:\n%s", s, d)
		}
	}
}

func TestDiffSnapshotDetectsNewComment(t *testing.T) {
	prev := issueSnapshot{Title: "T", Body: "B"}
	curr := issueSnapshot{
		Title: "T", Body: "B",
		Comments: []snapshotComment{{Author: "guettli", Body: "please also do X"}},
	}
	d := diffSnapshot(prev, curr)
	for _, s := range []string{"New comment by @guettli", "please also do X"} {
		if !strings.Contains(d, s) {
			t.Errorf("diff missing %q, got:\n%s", s, d)
		}
	}
}

func TestDiffSnapshotDetectsEditedComment(t *testing.T) {
	prev := issueSnapshot{
		Title: "T", Body: "B",
		Comments: []snapshotComment{{Author: "guettli", Body: "do X"}},
	}
	curr := issueSnapshot{
		Title: "T", Body: "B",
		Comments: []snapshotComment{{Author: "guettli", Body: "do Y"}},
	}
	d := diffSnapshot(prev, curr)
	for _, s := range []string{"was edited", "do X", "do Y"} {
		if !strings.Contains(d, s) {
			t.Errorf("diff missing %q, got:\n%s", s, d)
		}
	}
}

func TestWriteReadSnapshotRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := issueSnapshot{
		Title: "T", Body: "B",
		Comments: []snapshotComment{{Author: "u", Body: "c"}},
	}
	if err := writeSnapshot(dir, want); err != nil {
		t.Fatal(err)
	}
	got, ok, err := readSnapshot(dir)
	if err != nil || !ok {
		t.Fatalf("readSnapshot = (%+v, %v, %v)", got, ok, err)
	}
	if got.Title != want.Title || got.Body != want.Body || len(got.Comments) != 1 || got.Comments[0] != want.Comments[0] {
		t.Errorf("round trip mismatch: got %+v want %+v", got, want)
	}
}

func TestReadSnapshotMissingReturnsFalse(t *testing.T) {
	dir := t.TempDir()
	_, ok, err := readSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Error("missing snapshot file should report ok=false")
	}
}

func TestDeleteSnapshotRemovesFile(t *testing.T) {
	dir := t.TempDir()
	snap := issueSnapshot{Title: "T", Body: "B"}
	if err := writeSnapshot(dir, snap); err != nil {
		t.Fatal(err)
	}
	if err := deleteSnapshot(dir); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := readSnapshot(dir); ok {
		t.Error("snapshot still present after delete")
	}
	// Deleting again is a no-op.
	if err := deleteSnapshot(dir); err != nil {
		t.Errorf("second delete should be a no-op, got %v", err)
	}
}
