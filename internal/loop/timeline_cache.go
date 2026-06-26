package loop

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// timelineCacheFile is the per-issue file syncTimelineSection writes the
// computed segments to so the Web UI can render the timeline without a
// tracker of its own. It sits next to the run-XXXX/ directories under
// `<metaDir>/`. The format is deliberately self-contained (uses the same
// strings as the OpenAPI enum so the SPA can pass them through without
// translation) and only this file knows the wire format.
const timelineCacheFile = "timeline.json"

// cachedTimelineEvent / cachedTimelineSegment are the disk-and-JSON shape of
// one Event / Segment, with string-named Kind/Reason so the file is
// self-describing and immune to int-enum renumbering.
type cachedTimelineEvent struct {
	Kind    string    `json:"kind"`
	At      time.Time `json:"at"`
	Label   string    `json:"label"`
	RunName string    `json:"runName"`
	Success bool      `json:"success"`
}

type cachedTimelineSegment struct {
	From            time.Time           `json:"from"`
	To              time.Time           `json:"to"`
	DurationSeconds int64               `json:"durationSeconds"`
	Reason          string              `json:"reason"`
	FromEvent       cachedTimelineEvent `json:"fromEvent"`
	ToEvent         cachedTimelineEvent `json:"toEvent"`
}

// cachedTimeline is the file payload: a versioned envelope + segments.
type cachedTimeline struct {
	Version  int                     `json:"version"`
	Segments []cachedTimelineSegment `json:"segments"`
}

const timelineCacheVersion = 1

// writeTimelineCache replaces (or removes) the on-disk cache atomically. An
// empty segs writes nothing and removes any stale file: a fresh issue with
// no timeline should not look like one whose cache was never written. A
// missing metaDir is *not* an error for either branch: an issue that has
// never seen a run has no meta dir, and the cache simply does not exist.
func writeTimelineCache(metaDir string, segs []Segment) error {
	path := filepath.Join(metaDir, timelineCacheFile)
	if len(segs) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		return err
	}
	payload := cachedTimeline{
		Version:  timelineCacheVersion,
		Segments: make([]cachedTimelineSegment, 0, len(segs)),
	}
	for _, s := range segs {
		payload.Segments = append(payload.Segments, cachedTimelineSegment{
			From:            s.From,
			To:              s.To,
			DurationSeconds: int64(s.Duration() / time.Second),
			Reason:          string(s.Reason),
			FromEvent:       toCachedEvent(s.FromEvent),
			ToEvent:         toCachedEvent(s.ToEvent),
		})
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func toCachedEvent(e Event) cachedTimelineEvent {
	return cachedTimelineEvent{
		Kind:    e.Kind.String(),
		At:      e.At,
		Label:   e.Label,
		RunName: e.RunName,
		Success: e.Success,
	}
}
