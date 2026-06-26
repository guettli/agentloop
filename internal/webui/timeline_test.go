package webui

import (
	"os"
	"path/filepath"
	"testing"
)

// TestReadTimelineCacheRoundtrip verifies the parser handles the on-disk
// payload internal/loop/writeTimelineCache produces. Anchored to the same
// version envelope so a bump there will trip this test.
func TestReadTimelineCacheRoundtrip(t *testing.T) {
	dir := t.TempDir()
	const payload = `{
  "version": 1,
  "segments": [
    {
      "from": "2026-06-26T12:00:00Z",
      "to":   "2026-06-26T12:05:00Z",
      "durationSeconds": 300,
      "reason": "waiting-for-decision",
      "fromEvent": {"kind": "label-added", "at": "2026-06-26T12:00:00Z", "label": "loop/plan-done", "runName": "", "success": false},
      "toEvent":   {"kind": "label-added", "at": "2026-06-26T12:05:00Z", "label": "loop/code",      "runName": "", "success": false}
    }
  ]
}`
	if err := os.WriteFile(filepath.Join(dir, "timeline.json"), []byte(payload), 0o644); err != nil {
		t.Fatal(err)
	}
	segs, err := readTimelineCache(dir)
	if err != nil {
		t.Fatalf("readTimelineCache: %v", err)
	}
	if len(segs) != 1 {
		t.Fatalf("expected 1 segment, got %d", len(segs))
	}
	if segs[0].Reason != "waiting-for-decision" {
		t.Errorf("reason = %q, want waiting-for-decision", segs[0].Reason)
	}
	if segs[0].DurationSeconds != 300 {
		t.Errorf("durationSeconds = %d, want 300", segs[0].DurationSeconds)
	}
	if segs[0].FromEvent.Label != "loop/plan-done" {
		t.Errorf("fromEvent.label = %q, want loop/plan-done", segs[0].FromEvent.Label)
	}
}

// TestReadTimelineCacheMissingReturnsNil: an issue that has never been
// synced by the daemon has no cache file; the reader returns (nil, nil)
// rather than treating absence as a hard error.
func TestReadTimelineCacheMissingReturnsNil(t *testing.T) {
	dir := t.TempDir()
	segs, err := readTimelineCache(dir)
	if err != nil {
		t.Errorf("expected nil error for missing cache, got %v", err)
	}
	if segs != nil {
		t.Errorf("expected nil segments, got %#v", segs)
	}
}
