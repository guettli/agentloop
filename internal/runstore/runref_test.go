package runstore

import (
	"hash/fnv"
	"path/filepath"
	"strconv"
	"testing"
)

// TestParseRunDirRealLayout pins the real leader layout: run artifacts live under
// the issue's ".meta" metaDir (…/issues/<N>.meta/run-<ts>), not under the clone
// (…/issues/<N>). A worker's runDir is filepath.Dir(outputPath), so it always
// carries the ".meta" segment; ParseRunDir must accept it and round-trip.
func TestParseRunDirRealLayout(t *testing.T) {
	// Exactly the shape observed in production (issue #1089 smoke test #1111):
	runDir := "/data/agentloop/agentloop/issues/1111.meta/run-20260821T152715.213165386Z"
	ref, err := ParseRunDir(runDir)
	if err != nil {
		t.Fatalf("ParseRunDir(%q): %v", runDir, err)
	}
	if ref.Loop != "agentloop" || ref.Issue != 1111 || ref.RunTS != "20260821T152715.213165386Z" {
		t.Fatalf("ref = %+v, want loop=agentloop issue=1111 ts=20260821T152715.213165386Z", ref)
	}
	// Round-trip: Path() joined under the same base recovers the run dir.
	if got := filepath.Join("/data/agentloop", ref.Path()); got != runDir {
		t.Fatalf("round-trip = %q, want %q", got, runDir)
	}
}

// TestParseRunDirChatRuns pins the repo-chat layout (issue #1040): a synthetic
// chat key (>= ReservedChatKeyBase) is keyed under chat-runs/ instead of issues/,
// so the run dir carries a "chat-runs" segment. ParseRunDir must accept it and
// Path() must round-trip it back to the same chat-runs subtree — otherwise the
// PV-free worker cannot fetch its prompt (the original #1040 dispatch failure).
func TestParseRunDirChatRuns(t *testing.T) {
	key := ReservedChatKeyBase + 13856982
	runDir := "/data/agentloop/gitops/" + ChatRunsDirName + "/" +
		strconv.Itoa(key) + ".meta/run-20260829T080500.952421282Z"
	ref, err := ParseRunDir(runDir)
	if err != nil {
		t.Fatalf("ParseRunDir(%q): %v", runDir, err)
	}
	if ref.Loop != "gitops" || ref.Issue != key || ref.RunTS != "20260829T080500.952421282Z" {
		t.Fatalf("ref = %+v, want loop=gitops issue=%d ts=20260829T080500.952421282Z", ref, key)
	}
	// Path() must route the synthetic key back under chat-runs/, not issues/.
	if got := filepath.Join("/data/agentloop", ref.Path()); got != runDir {
		t.Fatalf("round-trip = %q, want %q", got, runDir)
	}
	// A real (sub-reserved) issue must still key under issues/.
	if got := (RunRef{Loop: "gitops", Issue: 42, RunTS: "x"}).Path(); got != "gitops/issues/42.meta/run-x" {
		t.Fatalf("real-issue Path() = %q, want gitops/issues/42.meta/run-x", got)
	}
}

// TestParseRunDirRejectsNonMeta guards the round-trip invariant: a run segment
// without the ".meta" suffix does not occur in production and must be rejected
// rather than silently misparsed (which is how the #1111 dispatch failed).
func TestParseRunDirRejectsNonMeta(t *testing.T) {
	if _, err := ParseRunDir("/base/loop/issues/7/run-x"); err == nil {
		t.Fatal("ParseRunDir accepted a non-.meta issue segment, want error")
	}
}

// TestChatRunKey proves the synthetic issue number a repo chat's runs are keyed
// under is stable, sits in the reserved chat keyspace, and matches the exact
// derivation the loop lane historically used (ReservedChatKeyBase + a bounded
// fnv32a of the id). The web UI resolves a chat's live run dir with this key
// while the loop dispatches under it, so a drift here would split the two onto
// different chat-runs/<key>.meta dirs (issue #1040 / #1288).
func TestChatRunKey(t *testing.T) {
	const id = "bff86b7574ca"
	k := ChatRunKey(id)
	if k != ChatRunKey(id) {
		t.Fatalf("ChatRunKey not stable for the same id")
	}
	if k < ReservedChatKeyBase || k >= ReservedChatKeyBase+chatRunKeySpan {
		t.Fatalf("key %d outside the reserved chat keyspace [%d, %d)",
			k, ReservedChatKeyBase, ReservedChatKeyBase+chatRunKeySpan)
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	want := ReservedChatKeyBase + int(h.Sum32()%chatRunKeySpan)
	if k != want {
		t.Fatalf("ChatRunKey(%q) = %d, want the historical %d", id, k, want)
	}
	if ChatRunKey("a") == ChatRunKey("b") {
		t.Fatalf("distinct ids produced the same key")
	}
}

func TestRunRefValidate(t *testing.T) {
	good := []RunRef{
		{Loop: "agentloop", Issue: 1, RunTS: "20260820T203915.647177841Z"},
		{Loop: "check-conditions", Issue: ChatRunKey("c"), RunTS: "sess-agentloop-check-conditions-issue-1"},
	}
	for _, r := range good {
		if err := r.Validate(); err != nil {
			t.Errorf("%+v: %v", r, err)
		}
	}
	bad := []RunRef{
		{Loop: "demo", Issue: 7, RunTS: "x/../../8.meta/run-v"},
		{Loop: "demo", Issue: 7, RunTS: `a\b`},
		{Loop: "demo", Issue: 7, RunTS: ".."},
		{Loop: "demo", Issue: 7, RunTS: ""},
		{Loop: "demo", Issue: 7, RunTS: "a\x00b"},
		{Loop: "../demo", Issue: 7, RunTS: "t"},
		{Loop: "", Issue: 7, RunTS: "t"},
		{Loop: "demo", Issue: 0, RunTS: "t"},
		{Loop: "demo", Issue: -1, RunTS: "t"},
	}
	for _, r := range bad {
		if err := r.Validate(); err == nil {
			t.Errorf("%+v: accepted", r)
		}
	}
}
