package loop

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/tracker"
)

// collectTimelineEvents builds the chronological list of Events for one issue
// by merging three independent sources:
//
//   - the forge's labeled/unlabeled timeline (when ListIssueLabelEvents is
//     supported — on other forges this returns an empty slice with no error
//     and the timeline degrades to runs-only),
//   - the issue's own CreatedAt and ClosedAt timestamps,
//   - the on-disk run directories under r.metaDir(issue.Number) plus the
//     run-stats.json sidecars that record each run's end time.
//
// The slice is returned unsorted; BuildTimeline owns ordering and grouping.
func (r *Runner) collectTimelineEvents(ctx context.Context, issue forges.Issue) ([]Event, error) {
	var events []Event

	// Label events. Forges without per-label timestamps return
	// ErrLabelTimingUnsupported; that is not a real failure here — we just
	// lose the label dimension and fall back to the runs-only timeline.
	labelEvents, err := r.Tracker.ListIssueLabelEvents(ctx, issue.Number)
	if err != nil && !errors.Is(err, tracker.ErrLabelTimingUnsupported) {
		return nil, err
	}
	for _, le := range labelEvents {
		switch le.Action {
		case tracker.LabelActionLabeled:
			events = append(events, Event{Kind: EventLabelAdded, At: le.CreatedAt, Label: le.Name})
		case tracker.LabelActionUnlabeled:
			events = append(events, Event{Kind: EventLabelRemoved, At: le.CreatedAt, Label: le.Name})
		}
	}

	// ClosedAt (when set) terminates the trailing segment without a
	// synthetic "now" terminator — i.e. BuildTimeline shows the gap
	// between the last label/run event and the close, then stops. We do
	// not synthesise an "issue opened" event: practical issues receive a
	// loop/ label within seconds of creation, so an extra event would be
	// noise next to the matching LabelAdded.
	if issue.ClosedAt != nil && !issue.ClosedAt.IsZero() {
		events = append(events, Event{Kind: EventIssueClosed, At: *issue.ClosedAt})
	}

	// On-disk runs. Each run dir's start time is encoded in its name; the
	// matching end time (plus success/failure) is in run-stats.json. Older
	// runs without a sidecar contribute only a start event.
	runEvents, err := collectRunEvents(r.metaDir(issue.Number))
	if err != nil {
		return nil, err
	}
	events = append(events, runEvents...)

	return events, nil
}

// collectRunEvents reads every run directory under metaDir and emits the
// corresponding EventRunStart / EventRunEnd events. It is a thin convenience
// around meta.Store.RunStarts that adds the end-time / success bits from the
// sidecar produced by writeRunStats.
//
// A missing meta dir is not an error: an issue that has never been picked up
// by an agent simply has no run history. Malformed run dirs are skipped
// silently (they would also be skipped by meta.RunStarts).
func collectRunEvents(metaDir string) ([]Event, error) {
	store := meta.New(metaDir)
	starts, err := store.RunStarts()
	if err != nil {
		// meta.Store.RunStarts already turns os.ErrNotExist into a nil
		// slice; any error returned here is a real read failure.
		return nil, err
	}
	sort.Slice(starts, func(i, j int) bool { return starts[i].Before(starts[j]) })

	var out []Event
	for _, t := range starts {
		runName := runDirName(t)
		out = append(out, Event{Kind: EventRunStart, At: t, RunName: runName})

		stats, ok, err := readRunStats(filepath.Join(metaDir, runName))
		if err != nil {
			return nil, err
		}
		if !ok || stats.EndTime.IsZero() {
			continue
		}
		out = append(out, Event{
			Kind:        EventRunEnd,
			At:          stats.EndTime,
			RunName:     runName,
			Success:     stats.Success,
			RateLimited: stats.RateLimited,
		})
	}
	return out, nil
}

// runDirName mirrors meta.Store.CreateRun: "run-" + UTC formatted timestamp
// + "Z". Kept private to this file so the formatting lives next to the parser
// in collectRunEvents — the webui package has its own private copy for the
// same reason (see internal/webui/data.go:runDirName).
func runDirName(t time.Time) string {
	return "run-" + t.UTC().Format("20060102T150405.000000000") + "Z"
}

// readRunStats reads run-stats.json from runDir. A missing file (the run
// never reached writeRunStats) returns ok=false with no error. JSON decode
// errors are returned so a corrupt sidecar surfaces instead of being
// silently treated as "no end time".
func readRunStats(runDir string) (runStats, bool, error) {
	path := filepath.Join(runDir, "run-stats.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return runStats{}, false, nil
	}
	if err != nil {
		return runStats{}, false, err
	}
	var s runStats
	if err := json.Unmarshal(data, &s); err != nil {
		return runStats{}, false, err
	}
	return s, true, nil
}
