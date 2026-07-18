package buildinfo

import (
	"strings"
	"testing"
)

// TestParseChangelog covers PR-number extraction from the subject line, tolerant
// handling of malformed lines and the empty-file case (a build with no .git).
func TestParseChangelog(t *testing.T) {
	fixture := strings.Join([]string{
		`{"sha":"abc123","subject":"webui: add changelog page (#864)","body":"details","author":"guettlibot","date":"2026-07-18T15:15:01+02:00"}`,
		`{"sha":"def456","subject":"docs: fix typo","body":"","author":"anon","date":"2026-07-17T12:00:00+02:00"}`,
		`not-json-at-all`,
		`{"sha":"","subject":"empty sha should be dropped","body":"","author":"","date":""}`,
		`{"sha":"ghi789","subject":"chore: bump deps (#900)","body":"body","author":"bot","date":"2026-07-16T09:00:00+02:00"}`,
	}, "\n")

	got := parseChangelog([]byte(fixture))
	if len(got) != 3 {
		t.Fatalf("parseChangelog: len=%d, want 3; got=%+v", len(got), got)
	}
	if got[0].PR != 864 {
		t.Errorf("first entry PR=%d, want 864 (extracted from `(#864)`)", got[0].PR)
	}
	if got[1].PR != 0 {
		t.Errorf("subject without (#N) must leave PR=0; got %d", got[1].PR)
	}
	if got[2].PR != 900 {
		t.Errorf("third entry PR=%d, want 900", got[2].PR)
	}
}

// TestParseChangelogEmpty guards the local-build path: no changelog dump
// means the //go:embed file is empty and Changelog() returns nil rather than
// exploding.
func TestParseChangelogEmpty(t *testing.T) {
	for _, in := range [][]byte{nil, {}, []byte("\n\n"), []byte("   ")} {
		if got := parseChangelog(in); got != nil {
			t.Errorf("parseChangelog(%q) = %v, want nil", in, got)
		}
	}
}
