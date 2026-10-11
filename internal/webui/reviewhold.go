package webui

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// A review lane parks when its reviewing agent cannot start AT ALL — a bad
// credential, a retired model id, an unresolvable prompt tool: — so no pull
// request on that loop is reviewed. By design the park escalates NOTHING to
// NeedSupervisor (one fleet-level fault, not one escalation per issue; see
// internal/loop/reviewhold.go), which is exactly why it is otherwise invisible
// in the UI: unlike a coding failure there is no NeedSupervisor issue to notice,
// only a WARN log line and the agentloop_reviewer_hold metric. An operator
// watching the dashboard would see the review queue quietly stop moving with no
// explanation — the gap issue #705 (gitops) sat in for over an hour.
//
// This endpoint surfaces the daemon-wide parked-lane state so the SPA can render
// a global banner at the top of the UI, mirroring ClaudeAuthBanner /
// AgentQuotaBanner. It reads the same per-loop reviewer-hold.json the tick
// engine writes, so the banner tracks the real hold: it appears the moment a
// lane parks and clears on its own once a review run succeeds.

// reviewerHoldFileName is the per-loop park record the loop runner writes
// beside cooldown.json (internal/loop/reviewhold.go).
const reviewerHoldFileName = "reviewer-hold.json"

// ReviewHeldLoop names a loop whose review lane is parked right now, with the
// configuration the failing run pointed at (so the banner names a cause, not
// just "the reviewer") and when the park episode started.
type ReviewHeldLoop struct {
	Name    string
	Prompt  string
	Agent   string
	Detail  string
	ArmedAt time.Time
}

// reviewHoldRecord is the on-disk shape written by internal/loop. Kept in sync
// with loop.reviewerHoldFile's JSON tags; only the fields the banner needs are
// read.
type reviewHoldRecord struct {
	Until   time.Time `json:"until"`
	Prompt  string    `json:"prompt"`
	Agent   string    `json:"agent"`
	Detail  string    `json:"detail"`
	ArmedAt time.Time `json:"armedAt"`
}

// ReviewHold reads a loop's reviewer-hold.json. A missing file (the common case)
// returns a zero record with held=false. A parse error is returned so a
// malformed file is not silently read as "no hold" — the same rule Cooldown
// applies to its sibling file.
func (d *Data) ReviewHold(loopName string, now time.Time) (ReviewHeldLoop, bool, error) {
	path := filepath.Join(d.DataDir, loopName, reviewerHoldFileName)
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return ReviewHeldLoop{}, false, nil
	}
	if err != nil {
		return ReviewHeldLoop{}, false, err
	}
	var rec reviewHoldRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return ReviewHeldLoop{}, false, err
	}
	// Active exactly when the backstop has not elapsed — the same test
	// activeReviewerHold applies in the loop package. An elapsed hold is left on
	// disk (its signature must survive to keep the re-probe's failure silent),
	// so the file existing is NOT enough; the banner must not show a stale park.
	if rec.Until.IsZero() || !now.Before(rec.Until) {
		return ReviewHeldLoop{}, false, nil
	}
	return ReviewHeldLoop{
		Name:    loopName,
		Prompt:  rec.Prompt,
		Agent:   rec.Agent,
		Detail:  rec.Detail,
		ArmedAt: rec.ArmedAt.UTC(),
	}, true, nil
}

// ReviewHeldLoops returns the loops whose review lane is parked right now.
// Symmetric with AuthHeldLoops / QuotaHeldLoops: a loop whose reviewer-hold file
// is missing or malformed is simply not held, and a broken file must not hide
// the banner for the others. Sorted by Name for a stable order across polls.
func (d *Data) ReviewHeldLoops(now time.Time) []ReviewHeldLoop {
	loops, err := d.Loops()
	if err != nil {
		return nil
	}
	var held []ReviewHeldLoop
	for _, l := range loops {
		h, ok, err := d.ReviewHold(l.Name, now)
		if err != nil || !ok {
			continue
		}
		held = append(held, h)
	}
	sort.Slice(held, func(i, j int) bool { return held[i].Name < held[j].Name })
	return held
}

// reviewHoldStatus is the JSON body returned by GET /api/v1/review-holds.
type reviewHoldStatus struct {
	// Active is true when at least one loop's review lane is parked. The SPA
	// banner keys off this single flag.
	Active bool `json:"active"`

	// Loops carries per-loop detail so the banner can name the affected loops
	// and the cause. Sorted by Name. Empty when Active is false.
	Loops []reviewHoldLoop `json:"loops,omitempty"`
}

// reviewHoldLoop names one parked lane and why it parked.
type reviewHoldLoop struct {
	Name   string `json:"name"`
	Agent  string `json:"agent,omitempty"`
	Prompt string `json:"prompt,omitempty"`
	Detail string `json:"detail,omitempty"`
	// Since is when the park episode started (RFC3339 UTC), so the banner can
	// tell a minutes-old blip from a day-long park. Omitted when unknown (a
	// legacy file written before ArmedAt was recorded).
	Since string `json:"since,omitempty"`
}

// handleReviewHoldStatus (GET /api/v1/review-holds) reports the loops whose
// review lane is parked so the SPA can render a global banner. Authenticated
// per-handler (operator only), matching /api/v1/agent-quota and
// /api/v1/claude-auth — the daemon-wide state is not for anonymous callers.
func (s *Server) handleReviewHoldStatus(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticatedPrincipal(r); !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	out := reviewHoldStatus{}
	if s.cfg.Data == nil {
		writeJSON(w, http.StatusOK, out)
		return
	}
	held := s.cfg.Data.ReviewHeldLoops(s.now())
	if len(held) == 0 {
		writeJSON(w, http.StatusOK, out)
		return
	}
	out.Active = true
	out.Loops = make([]reviewHoldLoop, 0, len(held))
	for _, h := range held {
		rl := reviewHoldLoop{Name: h.Name, Agent: h.Agent, Prompt: h.Prompt, Detail: h.Detail}
		if !h.ArmedAt.IsZero() {
			rl.Since = h.ArmedAt.UTC().Format(time.RFC3339)
		}
		out.Loops = append(out.Loops, rl)
	}
	writeJSON(w, http.StatusOK, out)
}
