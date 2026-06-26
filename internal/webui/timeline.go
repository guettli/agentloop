package webui

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// TimelineSegment is the Web UI's view of one segment in the per-issue
// timeline (issue #502). It is the JSON-friendly mirror of
// internal/loop.Segment — kept in this package so the webui handler can
// serve it without depending on the loop package's runtime types. The
// daemon writes the file syncTimelineSection populates; this package only
// ever reads.
type TimelineSegment struct {
	From            time.Time     `json:"from"`
	To              time.Time     `json:"to"`
	DurationSeconds int64         `json:"durationSeconds"`
	Reason          string        `json:"reason"`
	FromEvent       TimelineEvent `json:"fromEvent"`
	ToEvent         TimelineEvent `json:"toEvent"`
}

// TimelineEvent is one lifecycle event referenced by a TimelineSegment. The
// shape matches the OpenAPI TimelineEvent schema 1:1.
type TimelineEvent struct {
	Kind    string    `json:"kind"`
	At      time.Time `json:"at"`
	Label   string    `json:"label"`
	RunName string    `json:"runName"`
	Success bool      `json:"success"`
}

// timelineCachePayload mirrors the on-disk envelope written by
// internal/loop/writeTimelineCache. Kept as an unexported type — the public
// surface is just []TimelineSegment.
type timelineCachePayload struct {
	Version  int               `json:"version"`
	Segments []TimelineSegment `json:"segments"`
}

// readTimelineCache returns the cached timeline segments for one issue, or
// (nil, nil) when no cache file has been written yet (e.g. the daemon has
// not synced this issue since the timeline feature shipped). A malformed
// file produces an error so a corrupt write is surfaced rather than
// silently rendered as "no timeline".
func readTimelineCache(metaDir string) ([]TimelineSegment, error) {
	data, err := os.ReadFile(filepath.Join(metaDir, "timeline.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var payload timelineCachePayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, err
	}
	return payload.Segments, nil
}
