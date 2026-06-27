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

// TestDiffSnapshotIgnoresTimelineChurn guards against issue #166: the
// server-rendered "<!-- agentloop:timeline -->" block grows a row on every
// run and the ui-link / summary blocks are bot-managed too. None of them is a
// user edit, so a body that differs only in those managed sections must diff
// to empty — otherwise each finished run re-triggers the issue-updated resume
// loop and spams "resuming (attempt N/M)" comments until the budget is spent.
func TestDiffSnapshotIgnoresTimelineChurn(t *testing.T) {
	body := func(timeline string) string {
		return "<!-- agentloop:ui-link -->\n[Open in AgentLoop UI](https://example/#/issues/x/166)\n<!-- /agentloop:ui-link -->\n\n" +
			"The Linux Build is a tgz: Better solutions?\n\n" +
			"<!-- agentloop:timeline -->\n" + timeline + "\n<!-- /agentloop:timeline -->\n\n" +
			summaryDelimiter + "<!-- agentloop-summary -->\nruns table v"
	}
	prev := issueSnapshot{Title: "T", Body: body("| 10:37 | started |")}
	curr := issueSnapshot{Title: "T", Body: body("| 10:37 | started |\n| 10:40 | succeeded |")}
	if d := diffSnapshot(prev, curr); d != "" {
		t.Errorf("timeline/summary churn must not diff, got:\n%s", d)
	}
}

// TestDiffSnapshotIgnoresManagedBlockInsertion is the asymmetric counterpart
// to TestDiffSnapshotIgnoresTimelineChurn: prev has only the user's body, and
// curr is that same body with one agentloop-managed block prepended (or
// appended). This is the exact pattern that re-triggered the issue-updated
// resume loop in issue #497 — refreshAndSummarize prepends the ui-link block
// after startOne captured its snapshot, and the post-run snapshot then saw
// the insertion as a fresh user edit. Every "agentloop:<name>" marker the
// loop writes back into the issue body must be filtered, not just the ones
// existing tests happened to cover.
func TestDiffSnapshotIgnoresManagedBlockInsertion(t *testing.T) {
	user := "please build a .deb"
	block := func(marker, content string) string {
		return "<!-- " + marker + " -->\n" + content + "\n<!-- /" + marker + " -->"
	}
	cases := []struct {
		name   string
		marker string
		body   string
	}{
		{"ui-link", "agentloop:ui-link", "[Open in AgentLoop UI](https://example/#/issues/x/497)"},
		{"timeline", "agentloop:timeline", "| 10:37 | started |"},
		{"waiting", "agentloop:waiting", "## agentloop\n\n- #1 (open)"},
		{"reverse-deps", "agentloop:reverse-deps", "## agentloop: reverse-dependencies\n\n- #2"},
		{"issue-link", "agentloop:issue-link", "Closes #1 — Title"},
		// planSectionMarker(name) is "agentloop:<name>", so a non-"plan"
		// prompt name like "codegen" still has to be stripped.
		{"prompt-named-plan", "agentloop:codegen", "plan body"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prev := issueSnapshot{Title: "T", Body: user}
			curr := issueSnapshot{Title: "T", Body: block(tc.marker, tc.body) + "\n\n" + user}
			if d := diffSnapshot(prev, curr); d != "" {
				t.Errorf("inserting %s block must not diff, got:\n%s", tc.marker, d)
			}
		})
	}
}

// A real edit to the user's own text (outside any managed block) must still be
// detected even when managed blocks surround it.
func TestDiffSnapshotDetectsUserEditAmongManagedBlocks(t *testing.T) {
	body := func(text string) string {
		return "<!-- agentloop:ui-link -->\nlink\n<!-- /agentloop:ui-link -->\n\n" +
			text + "\n\n<!-- agentloop:timeline -->\nrow\n<!-- /agentloop:timeline -->"
	}
	prev := issueSnapshot{Title: "T", Body: body("please build a .deb")}
	curr := issueSnapshot{Title: "T", Body: body("please build a .deb and an AppImage")}
	d := diffSnapshot(prev, curr)
	for _, s := range []string{"Body changed", "AppImage"} {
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
