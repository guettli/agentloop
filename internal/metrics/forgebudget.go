package metrics

import (
	"sort"
	"time"

	"github.com/guettli/agentloop/internal/forgeapi"
)

// forgeBudgetWindow is the rolling window of per-minute call buckets the
// registry retains so the Web UI can render calls-per-hour and project
// exhaustion without depending on an external metric store. Sized to bracket
// GitHub's core hourly quota reset (60 minutes) plus a bit of headroom.
const forgeBudgetWindow = 90 * time.Minute

// forgeBudgetBucketSize is the resolution of each rolling bucket. One minute
// keeps memory bounded (a few thousand buckets across the whole window even
// with a busy call mix) while still smoothing out sub-minute jitter enough for
// a linear projection to be meaningful.
const forgeBudgetBucketSize = time.Minute

// forgeBudgetKey is the label set counted in each rolling bucket. Loop is kept
// so a multi-loop deploy can attribute traffic; op / route / repo are the same
// dimensions the /metrics counter exposes so a Grafana panel and the Web UI
// stay comparable.
type forgeBudgetKey struct {
	Loop  string
	Op    string
	Route string
	Repo  string
}

// forgeBudgetBucket is one minute-sized slice of the rolling call series.
type forgeBudgetBucket struct {
	Start time.Time
	Calls map[forgeBudgetKey]uint64
}

// recordForgeBudgetCall folds one call into the rolling series, rotating out
// buckets older than forgeBudgetWindow. Must be called with r.mu held.
func (r *Registry) recordForgeBudgetCall(c forgeapi.CallEvent, now time.Time) {
	if now.IsZero() {
		now = time.Now()
	}
	slot := now.Truncate(forgeBudgetBucketSize)
	// Evict expired buckets.
	cutoff := slot.Add(-forgeBudgetWindow)
	trimmed := r.forgeBudgets[:0]
	for _, b := range r.forgeBudgets {
		if !b.Start.Before(cutoff) {
			trimmed = append(trimmed, b)
		}
	}
	r.forgeBudgets = trimmed

	// Find or create the current bucket. Newer buckets are appended; the slice
	// stays sorted by Start so the read side does not need to sort per call.
	var bucket *forgeBudgetBucket
	if n := len(r.forgeBudgets); n > 0 && r.forgeBudgets[n-1].Start.Equal(slot) {
		bucket = &r.forgeBudgets[n-1]
	} else {
		r.forgeBudgets = append(r.forgeBudgets, forgeBudgetBucket{
			Start: slot,
			Calls: make(map[forgeBudgetKey]uint64),
		})
		bucket = &r.forgeBudgets[len(r.forgeBudgets)-1]
	}
	bucket.Calls[forgeBudgetKey{
		Loop:  c.Loop,
		Op:    c.Op,
		Route: c.Route,
		Repo:  c.Repo,
	}]++
}

// ForgeAPIBudget is the read-side snapshot of the forge API call rate + the
// live rate-limit headroom. It is designed so a dashboard can render the four
// panels called out in issue #632: calls-per-hour breakdown, current
// headroom, projected exhaustion, and a warning threshold.
type ForgeAPIBudget struct {
	// WindowSeconds is the sample window the call rates are computed over.
	// The window is capped at whatever data the registry has retained since
	// process start — a freshly-started daemon reports a shorter window
	// rather than an unbounded rate extrapolated from a few calls.
	WindowSeconds int64

	// TotalCalls in the sample window. Renders under the "burn rate" panel.
	TotalCalls uint64

	// CallsPerHour is TotalCalls extrapolated to a 1h rate — the SPA's headline
	// figure alongside the resource's Limit.
	CallsPerHour float64

	// TopOps / TopRoutes / TopRepos are the call breakdowns by op / route /
	// repo sorted by call count descending. The list is capped so the UI does
	// not accidentally render thousands of rows when a low-cardinality label
	// blows out.
	TopOps    []ForgeAPICallBucket
	TopRoutes []ForgeAPICallBucket
	TopRepos  []ForgeAPICallBucket

	// Resources is the live rate-limit gauge, one entry per
	// (loop, repo, resource). Sorted by Loop, Repo, Resource for a stable
	// render order.
	Resources []ForgeAPIResourceBudget
}

// ForgeAPICallBucket is one row of the "top X by call volume" tables.
type ForgeAPICallBucket struct {
	Key   string
	Calls uint64
}

// ForgeAPIResourceBudget is one live rate-limit gauge alongside the linear
// projection of when Remaining hits zero at the current burn rate.
//
// The projection is intentionally a simple linear extrapolation, not a
// weighted moving average: rate-limit exhaustion is a "loud early warning"
// signal, and a simple straight-line ETA is easier to reason about at 03:00
// than a smoothed curve that swings around while the underlying rate is
// stable.
type ForgeAPIResourceBudget struct {
	Loop      string
	Repo      string
	Resource  string
	Remaining int64
	Limit     int64
	Used      int64

	// CallsPerHour is the observed burn rate for this (loop, repo) over the
	// sample window. Zero when no calls landed in the window.
	CallsPerHour float64

	// ProjectedExhaustionSeconds is Remaining ÷ (CallsPerHour/3600), i.e. how
	// many seconds until the budget hits zero at the current rate. Zero when
	// CallsPerHour is zero (no rate → no projection). Never negative.
	ProjectedExhaustionSeconds int64

	// Warn is true when the projection or the remaining budget crosses the
	// alert threshold (see forgeBudgetWarnThreshold). The SPA renders a loud
	// banner whenever any resource is warning so an operator sees the
	// exhaustion coming before a 403.
	Warn bool
}

// forgeBudgetWarnThreshold is the trip-wire for the early-warning banner.
// A resource is flagged as warning when either:
//   - fewer than 10% of the limit remain, or
//   - the projected exhaustion at the current rate is under 10 minutes.
//
// Both rules on purpose: a low-rate leak that eats the last 10% still needs
// eyes, and a sudden burst that would exhaust the whole 5000/h in the next 10
// minutes needs eyes even at 40% remaining.
const (
	forgeBudgetWarnRemainingRatio     = 0.10
	forgeBudgetWarnProjectionDuration = 10 * time.Minute
)

// forgeBudgetTopN caps the size of each "top X by volume" list.
const forgeBudgetTopN = 10

// ForgeAPIBudgetSnapshot returns a read-side view of the current forge-API
// call rate and rate-limit headroom, computed over the last forgeBudgetWindow
// of data. Safe to call concurrently with RecordCall / RecordRateLimit.
func (r *Registry) ForgeAPIBudgetSnapshot(now time.Time) ForgeAPIBudget {
	if r == nil {
		return ForgeAPIBudget{}
	}
	if now.IsZero() {
		now = time.Now()
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	windowStart := now.Add(-forgeBudgetWindow).Truncate(forgeBudgetBucketSize)
	// The window is capped at the oldest retained bucket so a freshly started
	// process doesn't over-extrapolate from a single minute's traffic.
	if len(r.forgeBudgets) > 0 {
		if oldest := r.forgeBudgets[0].Start; oldest.After(windowStart) {
			windowStart = oldest
		}
	}
	windowSeconds := int64(now.Sub(windowStart) / time.Second)
	if windowSeconds < 1 {
		windowSeconds = 1
	}

	var totalCalls uint64
	byOp := map[string]uint64{}
	byRoute := map[string]uint64{}
	byRepo := map[string]uint64{}
	// perLoopRepoCalls is the per-(loop, repo) burn rate the projection uses to
	// pair with a matching ratelimit gauge.
	perLoopRepoCalls := map[[2]string]uint64{}
	for _, b := range r.forgeBudgets {
		if b.Start.Before(windowStart) {
			continue
		}
		for k, v := range b.Calls {
			totalCalls += v
			byOp[k.Op] += v
			byRoute[k.Route] += v
			byRepo[k.Repo] += v
			perLoopRepoCalls[[2]string{k.Loop, k.Repo}] += v
		}
	}

	rate := float64(totalCalls) * 3600.0 / float64(windowSeconds)

	out := ForgeAPIBudget{
		WindowSeconds: windowSeconds,
		TotalCalls:    totalCalls,
		CallsPerHour:  rate,
		TopOps:        topN(byOp),
		TopRoutes:     topN(byRoute),
		TopRepos:      topN(byRepo),
	}

	// Resources: the most recent gauge reading per (loop, repo, resource).
	// forgeAPILimits is stored as a rendered series suffix; parse it back to
	// its labels here rather than teach every caller the on-disk format.
	type resKey struct{ loop, repo, resource string }
	resources := map[resKey]*ForgeAPIResourceBudget{}
	for series, v := range r.forgeAPILimits {
		metric, labels := splitSeries(series)
		loop := labels["loop"]
		repo := labels["repo"]
		resource := labels["resource"]
		key := resKey{loop, repo, resource}
		res, ok := resources[key]
		if !ok {
			res = &ForgeAPIResourceBudget{Loop: loop, Repo: repo, Resource: resource}
			resources[key] = res
		}
		switch metric {
		case forgeAPIRateLimitMetric:
			res.Remaining = v
		case forgeAPIRateLimitMaxMetric:
			res.Limit = v
		case forgeAPIRateLimitUsedMetric:
			res.Used = v
		}
	}
	for key, res := range resources {
		burn := perLoopRepoCalls[[2]string{key.loop, key.repo}]
		if burn > 0 {
			res.CallsPerHour = float64(burn) * 3600.0 / float64(windowSeconds)
		}
		if res.CallsPerHour > 0 && res.Remaining > 0 {
			// Remaining calls / (calls per hour) → seconds until zero.
			eta := float64(res.Remaining) * 3600.0 / res.CallsPerHour
			if eta < 0 {
				eta = 0
			}
			res.ProjectedExhaustionSeconds = int64(eta)
		}
		res.Warn = shouldWarn(*res)
		out.Resources = append(out.Resources, *res)
	}
	sort.Slice(out.Resources, func(i, j int) bool {
		a, b := out.Resources[i], out.Resources[j]
		if a.Loop != b.Loop {
			return a.Loop < b.Loop
		}
		if a.Repo != b.Repo {
			return a.Repo < b.Repo
		}
		return a.Resource < b.Resource
	})
	return out
}

// shouldWarn implements the trip-wire described on forgeBudgetWarnThreshold.
// Extracted so the tests can exercise the rules without setting up a whole
// registry.
func shouldWarn(r ForgeAPIResourceBudget) bool {
	if r.Limit > 0 {
		remainingRatio := float64(r.Remaining) / float64(r.Limit)
		if remainingRatio <= forgeBudgetWarnRemainingRatio {
			return true
		}
	}
	if r.ProjectedExhaustionSeconds > 0 &&
		r.ProjectedExhaustionSeconds <= int64(forgeBudgetWarnProjectionDuration/time.Second) {
		return true
	}
	return false
}

// topN sorts a label→count map by count descending and returns the top
// forgeBudgetTopN rows. Keys with an empty label (unattributed) sort last
// within a tie so the "unknown" bucket never crowds out real callers.
func topN(m map[string]uint64) []ForgeAPICallBucket {
	rows := make([]ForgeAPICallBucket, 0, len(m))
	for k, v := range m {
		if v == 0 {
			continue
		}
		rows = append(rows, ForgeAPICallBucket{Key: k, Calls: v})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Calls != rows[j].Calls {
			return rows[i].Calls > rows[j].Calls
		}
		if rows[i].Key == "" {
			return false
		}
		if rows[j].Key == "" {
			return true
		}
		return rows[i].Key < rows[j].Key
	})
	if len(rows) > forgeBudgetTopN {
		rows = rows[:forgeBudgetTopN]
	}
	return rows
}

// splitSeries parses a rendered series string ("metric{k=\"v\",…}") back into
// its metric name and label map. Whitespace inside label values is not
// meaningful for the labels this file consumes, so the parser stays small.
func splitSeries(series string) (string, map[string]string) {
	name := series
	labels := map[string]string{}
	i := indexByte(series, '{')
	if i < 0 {
		return name, labels
	}
	name = series[:i]
	body := series[i+1:]
	if j := lastIndexByte(body, '}'); j >= 0 {
		body = body[:j]
	}
	for len(body) > 0 {
		eq := indexByte(body, '=')
		if eq < 0 {
			break
		}
		k := body[:eq]
		rest := body[eq+1:]
		if len(rest) == 0 || rest[0] != '"' {
			break
		}
		rest = rest[1:]
		end := indexByte(rest, '"')
		if end < 0 {
			break
		}
		labels[k] = rest[:end]
		body = rest[end+1:]
		if len(body) > 0 && body[0] == ',' {
			body = body[1:]
		}
	}
	return name, labels
}

// indexByte / lastIndexByte are tiny inline helpers so this file does not have
// to reach for the strings package for two operations.
func indexByte(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return -1
}

func lastIndexByte(s string, b byte) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == b {
			return i
		}
	}
	return -1
}
