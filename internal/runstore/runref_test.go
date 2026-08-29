package runstore

import (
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
