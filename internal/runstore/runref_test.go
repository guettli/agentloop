package runstore

import (
	"path/filepath"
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

// TestParseRunDirRejectsNonMeta guards the round-trip invariant: a run segment
// without the ".meta" suffix does not occur in production and must be rejected
// rather than silently misparsed (which is how the #1111 dispatch failed).
func TestParseRunDirRejectsNonMeta(t *testing.T) {
	if _, err := ParseRunDir("/base/loop/issues/7/run-x"); err == nil {
		t.Fatal("ParseRunDir accepted a non-.meta issue segment, want error")
	}
}
