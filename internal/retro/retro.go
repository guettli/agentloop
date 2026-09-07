// Package retro aggregates recent agent runs across every configured loop
// into a single retrospective report — the answer to "look at the last N days
// of runs and find something to improve" without hand-rolling a shell + Python
// walk over repo-data/ (issue #937).
//
// The data source is each per-run run-stats.json sidecar that internal/loop
// writes after every finished run (see internal/loop/summary.go): a small
// JSON blob carrying end time, token counts, cost and success. For failed
// runs the aggregator also parses output.json (via agent.ReadResult) so the
// report can quote the actual error message. Runs that never reached
// output.json (infra-side failures) fall back to start-failure.json instead.
package retro

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/configdb"
)

// metaSuffix mirrors internal/loop's NNNN.meta naming.
const metaSuffix = ".meta"

// runPrefix mirrors internal/meta's run-<timestamp> naming.
const runPrefix = "run-"

// runTimeLayout mirrors internal/meta.runTimeLayout: the UTC timestamp
// embedded in a run-directory name.
const runTimeLayout = "20060102T150405.000000000"

// startFailureFile mirrors internal/loop.StartFailureFile. Duplicated here so
// the retro package does not pull the loop runner into its dependency graph
// (mirrors the same trick status.go plays on its metaDirNumber helper).
const startFailureFile = "start-failure.json"

// runStatsFile is the per-run sidecar written by internal/loop.writeRunStats.
const runStatsFile = "run-stats.json"

// DefaultLimit is the fallback Top-N size for the "most retried" and "most
// expensive" leaderboards when Options.Limit is not set. Ten rows fits a
// terminal comfortably and matches the granularity of a manual retro.
const DefaultLimit = 10

// Options configures a retro report build.
type Options struct {
	// Since is the inclusive lower bound of the window. Runs whose EndTime is
	// before Since are ignored.
	Since time.Time

	// Until is the exclusive upper bound. The zero value means "no upper
	// bound" and everything up to now is included; callers that want a
	// deterministic build (tests, cron) pass an explicit Until.
	Until time.Time

	// Limit caps the "top N retried issues", "most expensive runs" and
	// per-failure-class run listings. Non-positive falls back to DefaultLimit.
	Limit int
}

// Report is the aggregated retro. All numbers are sums over runs whose EndTime
// lies in [Options.Since, Options.Until).
type Report struct {
	// Since / Until are echoed back so a caller rendering the report does
	// not need to hold onto the original Options struct.
	Since time.Time `json:"since"`
	Until time.Time `json:"until"`

	// TotalRuns is the number of runs contributing to the report; Successes
	// and Failures sum to TotalRuns.
	TotalRuns int `json:"totalRuns"`
	Successes int `json:"successes"`
	Failures  int `json:"failures"`

	// TotalCostUSD sums the per-run CostUSD as recorded in run-stats.json.
	// Older runs whose acpx build did not emit a cost contribute zero here;
	// EstimatedCostUSD adds the flat-rate estimate on top for those runs.
	TotalCostUSD float64 `json:"totalCostUSD"`

	// EstimatedCostUSD is TotalCostUSD plus the flat-rate estimate for runs
	// whose CostUSD was zero (older acpx builds). Callers surface it labelled
	// as an estimate so a reader knows the number is a lower-bound reality
	// check, not a billing figure.
	EstimatedCostUSD float64 `json:"estimatedCostUSD"`

	TotalInputTokens  int64 `json:"totalInputTokens"`
	TotalOutputTokens int64 `json:"totalOutputTokens"`

	// PeakContextUsed is the maximum ContextUsed value across every run in
	// the window — the answer to "how close did any run come to filling its
	// context?".
	PeakContextUsed int `json:"peakContextUsed"`

	// Issues holds every issue with at least one run in the window, sorted
	// by loop name then issue number so a raw dump is stable.
	Issues []IssueSummary `json:"issues"`

	// TopRetried lists the issues with the most runs in the window, capped
	// at Options.Limit and sorted by Runs desc (Failures desc as tiebreaker).
	// Answers "which issue burnt the most retries?".
	TopRetried []IssueSummary `json:"topRetried"`

	// TopExpensive lists the most expensive successful runs, capped at
	// Options.Limit and sorted by CostUSD desc. Failed runs are excluded so
	// this leaderboard is a "budget went where" list rather than a "burned
	// money on a broken run" list — the failure classes below capture that.
	TopExpensive []RunSummary `json:"topExpensive"`

	// FailedRuns is every failure in the window with its extracted error
	// message and failure class, sorted newest-first. Capped at 5×Limit so a
	// noisy window still fits a screen; the total-Failures count above is the
	// true denominator.
	FailedRuns []RunSummary `json:"failedRuns"`

	// FailureClasses aggregates the classified failure counts (rate_limit,
	// auth, timeout, crash, infra, transient, other, no_output), sorted by
	// Count desc.
	FailureClasses []FailureClassCount `json:"failureClasses"`

	// ByModel groups runs by the effective model that produced them (issue
	// #975), sorted by Runs desc. Answers "which model burnt the budget /
	// hit the failures / came closest to filling its context?" — the 200k vs
	// 1M head-room question that ContextSize alone could not settle. Runs
	// whose sidecar carried no model id bucket under ModelUnknown.
	ByModel []ModelSummary `json:"byModel"`
}

// IssueSummary is one issue's contribution to the report.
type IssueSummary struct {
	Loop              string  `json:"loop"`
	Number            int     `json:"number"`
	Runs              int     `json:"runs"`
	Successes         int     `json:"successes"`
	Failures          int     `json:"failures"`
	TotalCostUSD      float64 `json:"totalCostUSD"`
	EstimatedCostUSD  float64 `json:"estimatedCostUSD"`
	TotalInputTokens  int64   `json:"totalInputTokens"`
	TotalOutputTokens int64   `json:"totalOutputTokens"`
	PeakContextUsed   int     `json:"peakContextUsed"`
}

// RunSummary is one run's contribution to the report.
type RunSummary struct {
	Loop         string    `json:"loop"`
	IssueNumber  int       `json:"issueNumber"`
	RunName      string    `json:"runName"`
	StartTime    time.Time `json:"startTime"`
	EndTime      time.Time `json:"endTime"`
	Success      bool      `json:"success"`
	CostUSD      float64   `json:"costUSD"`
	InputTokens  int       `json:"inputTokens"`
	OutputTokens int       `json:"outputTokens"`
	ContextUsed  int       `json:"contextUsed"`
	// Model is the effective model id recorded in run-stats.json, or empty
	// when the sidecar carried none (older acpx builds, or a run written
	// before the field existed). Groups cost and failures by model (issue
	// #975).
	Model string `json:"model,omitempty"`
	// ErrorKind is the classified errorKind (e.g. "rate_limit") from
	// output.json, or empty when the failure did not carry one.
	ErrorKind string `json:"errorKind,omitempty"`
	// ErrorMessage is the extracted human-facing failure line: from
	// output.json's error.message when the agent produced one, from
	// start-failure.json's message when it did not.
	ErrorMessage string `json:"errorMessage,omitempty"`
	// FailureClass is one of: rate_limit, auth, timeout, crash, infra,
	// capacity, oom, transient, other, no_output. See classifyFailure.
	FailureClass string `json:"failureClass,omitempty"`
}

// FailureClassCount is one entry in the failure-class leaderboard.
type FailureClassCount struct {
	Class string `json:"class"`
	Count int    `json:"count"`
}

// ModelUnknown is the bucket label for runs whose run-stats.json carried no
// model id — older acpx builds, runs written before the field existed, or a
// run that never got past session setup. Kept as a constant so the formatter
// can reference it without a magic string.
const ModelUnknown = "(unknown)"

// ModelSummary is one model's contribution to the report — the per-model
// breakdown that lets retro tell a 200k-window run from a 1M-window one
// without re-parsing output.json (issue #975).
type ModelSummary struct {
	Model            string  `json:"model"`
	Runs             int     `json:"runs"`
	Successes        int     `json:"successes"`
	Failures         int     `json:"failures"`
	TotalCostUSD     float64 `json:"totalCostUSD"`
	EstimatedCostUSD float64 `json:"estimatedCostUSD"`
	PeakContextUsed  int     `json:"peakContextUsed"`
}

// Failure-class labels. Kept as constants so a caller (or a formatter) can
// reference them without a magic string.
const (
	FailureClassRateLimit = "rate_limit"
	FailureClassAuth      = "auth"
	FailureClassTimeout   = "timeout"
	FailureClassCrash     = "crash"
	FailureClassInfra     = "infra"
	FailureClassCapacity  = "capacity"
	FailureClassOOM       = "oom"
	FailureClassTransient = "transient"
	FailureClassOther     = "other"
	FailureClassNoOutput  = "no_output"
)

// runStatsOnDisk mirrors internal/loop.runStats decoded field-by-field. The
// retro package intentionally does not import internal/loop — a diagnostic
// aggregator that pulls the runner in as a compile-time dependency has too
// many transitive deps and slows tests down. Kept in step manually.
type runStatsOnDisk struct {
	EndTime      time.Time `json:"endTime"`
	InputTokens  int       `json:"inputTokens"`
	OutputTokens int       `json:"outputTokens"`
	TotalTokens  int       `json:"totalTokens,omitempty"`
	ContextUsed  int       `json:"contextUsed,omitempty"`
	CostUSD      float64   `json:"costUSD,omitempty"`
	Model        string    `json:"model,omitempty"`
	Success      bool      `json:"success"`
	// ErrorKind is the loop's own failure classification (see
	// internal/loop.writeRunStats). Only "timeout" is consumed here — it is the
	// run watchdog's authoritative verdict for a worker killed at the Job
	// deadline, whose crashed, result-less output.json classifyFailure would
	// otherwise bucket as a generic crash (issue #974). Empty on successful
	// runs and on sidecars written before the field existed.
	ErrorKind string `json:"errorKind,omitempty"`
}

// startFailureOnDisk mirrors internal/loop.startFailure the same way.
type startFailureOnDisk struct {
	EndTime      time.Time `json:"endTime"`
	Reason       string    `json:"reason"`
	Message      string    `json:"message"`
	AgentStarted bool      `json:"agentStarted"`
	Timeout      bool      `json:"timeout"`
	Kind         string    `json:"kind,omitempty"`
}

// Build walks every loop in the config store and returns the aggregated retro
// report. A missing loop directory (a repo whose runtime data has not been
// populated yet) is skipped silently. Failures reading one run directory do
// not abort the walk — a broken sidecar is dropped and the rest of the report
// still lands.
func Build(ctx context.Context, store *configdb.Store, dataDir string, opts Options) (*Report, error) {
	if store == nil {
		return nil, errors.New("retro: config store not wired")
	}
	repos, err := store.LoadAll(ctx)
	if err != nil {
		return nil, err
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}

	rep := &Report{Since: opts.Since, Until: opts.Until}
	perIssue := make(map[string]*IssueSummary)
	var allRuns []RunSummary

	for _, repo := range repos {
		issuesDir := filepath.Join(dataDir, repo.Name, "issues")
		metaEntries, err := os.ReadDir(issuesDir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, me := range metaEntries {
			if !me.IsDir() {
				continue
			}
			n, ok := metaDirNumber(me.Name())
			if !ok {
				continue
			}
			metaDir := filepath.Join(issuesDir, me.Name())
			runEntries, err := os.ReadDir(metaDir)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return nil, err
			}
			for _, re := range runEntries {
				if !re.IsDir() || !strings.HasPrefix(re.Name(), runPrefix) {
					continue
				}
				runDir := filepath.Join(metaDir, re.Name())
				rs, ok := readRunSummary(repo.Name, n, re.Name(), runDir, opts)
				if !ok {
					continue
				}
				key := repo.Name + "\x00" + strconv.Itoa(n)
				agg, ok := perIssue[key]
				if !ok {
					agg = &IssueSummary{Loop: repo.Name, Number: n}
					perIssue[key] = agg
				}
				accumulateIssue(agg, rs)
				accumulateReport(rep, rs)
				allRuns = append(allRuns, rs)
			}
		}
	}

	rep.Issues = collectIssues(perIssue)
	rep.TopRetried = topRetried(rep.Issues, limit)
	rep.TopExpensive = topExpensive(allRuns, limit)
	rep.FailedRuns = collectFailedRuns(allRuns, 5*limit)
	rep.FailureClasses = collectFailureClasses(allRuns)
	rep.ByModel = collectByModel(allRuns)
	return rep, nil
}

// readRunSummary loads one run's stats + (on failure) its extracted error
// message. The ok=false path covers: missing/malformed run-stats.json, an
// EndTime outside the window, and clock-skew-produced non-positive durations.
func readRunSummary(loopName string, issueNumber int, runName, runDir string, opts Options) (RunSummary, bool) {
	statsPath := filepath.Join(runDir, runStatsFile)
	data, err := os.ReadFile(statsPath)
	if err != nil {
		return RunSummary{}, false
	}
	var st runStatsOnDisk
	if err := json.Unmarshal(data, &st); err != nil {
		return RunSummary{}, false
	}
	if st.EndTime.IsZero() {
		return RunSummary{}, false
	}
	endUTC := st.EndTime.UTC()
	if endUTC.Before(opts.Since) {
		return RunSummary{}, false
	}
	if !opts.Until.IsZero() && !endUTC.Before(opts.Until) {
		return RunSummary{}, false
	}
	rs := RunSummary{
		Loop:         loopName,
		IssueNumber:  issueNumber,
		RunName:      runName,
		EndTime:      endUTC,
		Success:      st.Success,
		CostUSD:      st.CostUSD,
		InputTokens:  st.InputTokens,
		OutputTokens: st.OutputTokens,
		ContextUsed:  st.ContextUsed,
		Model:        st.Model,
	}
	if t, ok := runStartFromName(runName); ok {
		rs.StartTime = t
	}
	if !rs.Success {
		enrichFailure(&rs, runDir, st.ErrorKind)
	}
	return rs, true
}

// enrichFailure fills in ErrorKind / ErrorMessage / FailureClass for a failed
// run. Prefers output.json's classified error (agent-side failure); falls back
// to start-failure.json (infra-side failure) when the agent never wrote an
// output.
//
// A failure whose output.json parses cleanly to Result.Success == true but
// run-stats.json marked it failed (e.g. a run cancelled after acpx returned
// end_turn) still lands here — the classify path treats it as no_output so
// the caller sees the mismatch instead of a silent zero.
func enrichFailure(rs *RunSummary, runDir, sidecarErrorKind string) {
	// The run watchdog's timeout verdict, recorded in run-stats.json, is
	// authoritative and takes precedence over the crashed, result-less
	// output.json a Job deadline leaves behind — without this the run would
	// classifyFailure into the generic crash bucket even though it was a
	// 30-minute wall-clock kill (issue #974). Pull the human-facing message
	// from start-failure.json, which handleTimeout wrote alongside.
	if sidecarErrorKind == FailureClassTimeout {
		rs.ErrorKind = FailureClassTimeout
		rs.FailureClass = FailureClassTimeout
		if sf, ok := readStartFailure(runDir); ok {
			rs.ErrorMessage = firstLine(sf.Message)
			if rs.ErrorMessage == "" {
				rs.ErrorMessage = sf.Reason
			}
		}
		return
	}
	if res, err := agent.ReadResult(runDir); err == nil {
		rs.ErrorKind = res.ErrorKind
		rs.ErrorMessage = firstLine(res.ErrorMessage)
		rs.FailureClass = classifyFailure(res, runDir)
		if rs.FailureClass != "" {
			// Rate-limit failures often carry the reset-time hint on the same
			// line as the error, which is useful in a retro — keep it.
			return
		}
	}
	// Fall through to start-failure.json for runs that never got a usable
	// output.json.
	if sf, ok := readStartFailure(runDir); ok {
		if rs.ErrorMessage == "" {
			rs.ErrorMessage = firstLine(sf.Message)
			if rs.ErrorMessage == "" {
				rs.ErrorMessage = sf.Reason
			}
		}
		if rs.ErrorKind == "" {
			rs.ErrorKind = sf.Reason
		}
		rs.FailureClass = classifyStartFailure(sf)
		return
	}
	if rs.FailureClass == "" {
		rs.FailureClass = FailureClassNoOutput
	}
}

// classifyFailure buckets an agent.Result into one of the FailureClass* labels.
// Returns "" when the result is not obviously classifiable (no error message,
// not crashed) so the caller falls back to start-failure.json before giving up.
//
// The quota check consults the run's stderr as well as the result, because a
// session that failed to start reports only acpx's generic wrapper and hides
// the quota error on stderr. This must stay in step with the loop runner's
// rateLimitFailure: a run the loop parked as rate-limited would otherwise be
// counted as transient here, and the retro is what we measure the classifiers
// with (issue #792).
func classifyFailure(res agent.Result, runDir string) string {
	if agent.IsRateLimit(res) {
		return FailureClassRateLimit
	}
	if agent.IsAuthError(res) {
		return FailureClassAuth
	}
	// Only now the stderr fallback, and only for a result that carries no cause
	// of its own — the same gate and the same order as the loop runner, so a run
	// the loop parked as an auth hold is not counted here as a quota hit.
	if agent.CauseOnlyOnStderr(res) && agent.RateLimitLine(readStderr(runDir), time.Now()) != "" {
		return FailureClassRateLimit
	}
	if res.Crashed {
		return FailureClassCrash
	}
	if res.ErrorMessage != "" {
		if agent.TransientError(res.ErrorMessage) {
			return FailureClassTransient
		}
		return FailureClassOther
	}
	return ""
}

// classifyStartFailure buckets a start-failure sidecar. The Kind field is the
// runner's own diagnosis ("infra", "timeout", "setup", "capacity", "oom");
// Reason carries the specific classifier verdict.
func classifyStartFailure(sf startFailureOnDisk) string {
	if sf.Timeout || strings.EqualFold(sf.Kind, "timeout") {
		return FailureClassTimeout
	}
	// Capacity gets its own class rather than folding into infra: the cluster
	// being full is not breakage, and a retro that reports it as an infra
	// failure sends the reader hunting for a fault that does not exist
	// (issue #1086).
	if strings.EqualFold(sf.Kind, "capacity") {
		return FailureClassCapacity
	}
	// An OOM kill gets its own class rather than folding into crash/infra: it
	// is a memory-sizing signal (raise the limit or shrink the task), not a
	// code fault, so a retro that buckets it as a generic crash sends the
	// reader hunting for the wrong problem (issue #1175).
	if strings.EqualFold(sf.Kind, "oom") {
		return FailureClassOOM
	}
	if strings.EqualFold(sf.Kind, "infra") || strings.EqualFold(sf.Kind, "setup") {
		return FailureClassInfra
	}
	return FailureClassNoOutput
}

// readStartFailure reads runDir/start-failure.json into a startFailureOnDisk.
// The second return is false when the file is absent, unreadable, or malformed
// — the caller then treats the run as a plain no_output.
func readStartFailure(runDir string) (startFailureOnDisk, bool) {
	data, err := os.ReadFile(filepath.Join(runDir, startFailureFile))
	if err != nil {
		return startFailureOnDisk{}, false
	}
	var sf startFailureOnDisk
	if err := json.Unmarshal(data, &sf); err != nil {
		return startFailureOnDisk{}, false
	}
	return sf, true
}

// firstLine returns the first non-empty trimmed line of s. Multi-line error
// messages are compressed to one line so a retro report stays scannable — the
// full body is still in output.json for a follow-up dive.
func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			return line
		}
	}
	return ""
}

// accumulateIssue folds one run into its issue's running totals. The estimated
// cost is added even when CostUSD is populated, so the two totals mean:
// TotalCostUSD is "acpx told us this much" and EstimatedCostUSD is "acpx or
// our fallback would price this much" — a lower bound on real cost.
func accumulateIssue(agg *IssueSummary, rs RunSummary) {
	agg.Runs++
	if rs.Success {
		agg.Successes++
	} else {
		agg.Failures++
	}
	agg.TotalCostUSD += rs.CostUSD
	agg.EstimatedCostUSD += estimateCost(rs)
	agg.TotalInputTokens += int64(rs.InputTokens)
	agg.TotalOutputTokens += int64(rs.OutputTokens)
	if rs.ContextUsed > agg.PeakContextUsed {
		agg.PeakContextUsed = rs.ContextUsed
	}
}

// accumulateReport folds one run into the report's grand totals.
func accumulateReport(rep *Report, rs RunSummary) {
	rep.TotalRuns++
	if rs.Success {
		rep.Successes++
	} else {
		rep.Failures++
	}
	rep.TotalCostUSD += rs.CostUSD
	rep.EstimatedCostUSD += estimateCost(rs)
	rep.TotalInputTokens += int64(rs.InputTokens)
	rep.TotalOutputTokens += int64(rs.OutputTokens)
	if rs.ContextUsed > rep.PeakContextUsed {
		rep.PeakContextUsed = rs.ContextUsed
	}
}

// estimateCost returns the run's CostUSD when acpx recorded one, otherwise the
// flat-rate estimate from its token counts. Runs that recorded zero tokens
// contribute zero — an in-flight or infra-failed run.
func estimateCost(rs RunSummary) float64 {
	return agent.EstimateCost(rs.CostUSD, rs.InputTokens, rs.OutputTokens)
}

// collectIssues flattens the per-issue accumulator map into a slice sorted by
// loop name asc, then issue number asc — a deterministic order the JSON dump
// and the text formatter both rely on.
func collectIssues(m map[string]*IssueSummary) []IssueSummary {
	out := make([]IssueSummary, 0, len(m))
	for _, s := range m {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Loop != out[j].Loop {
			return out[i].Loop < out[j].Loop
		}
		return out[i].Number < out[j].Number
	})
	return out
}

// topRetried returns the limit issues with the most runs, sorted by Runs
// desc. Ties break on Failures desc so a hot-loop issue that keeps failing
// sorts above one that just retried a lot silently, and finally on
// (Loop, Number) for stability. Issues with only one run are excluded — a
// single run is not a retry pattern.
func topRetried(issues []IssueSummary, limit int) []IssueSummary {
	filtered := make([]IssueSummary, 0, len(issues))
	for _, s := range issues {
		if s.Runs > 1 {
			filtered = append(filtered, s)
		}
	}
	sort.Slice(filtered, func(i, j int) bool {
		a, b := filtered[i], filtered[j]
		if a.Runs != b.Runs {
			return a.Runs > b.Runs
		}
		if a.Failures != b.Failures {
			return a.Failures > b.Failures
		}
		if a.Loop != b.Loop {
			return a.Loop < b.Loop
		}
		return a.Number < b.Number
	})
	if len(filtered) > limit {
		filtered = filtered[:limit]
	}
	return filtered
}

// topExpensive returns the limit most expensive successful runs. Failures are
// excluded so this leaderboard is a "budget went where" list — the failure
// classes below already flag runs that burned money on a broken outcome.
func topExpensive(runs []RunSummary, limit int) []RunSummary {
	filtered := make([]RunSummary, 0, len(runs))
	for _, r := range runs {
		if r.Success {
			filtered = append(filtered, r)
		}
	}
	sort.Slice(filtered, func(i, j int) bool {
		ci, cj := estimateCost(filtered[i]), estimateCost(filtered[j])
		if ci != cj {
			return ci > cj
		}
		return filtered[i].EndTime.After(filtered[j].EndTime)
	})
	if len(filtered) > limit {
		filtered = filtered[:limit]
	}
	return filtered
}

// collectFailedRuns returns every failure, sorted newest-first and capped at
// limit rows.
func collectFailedRuns(runs []RunSummary, limit int) []RunSummary {
	out := make([]RunSummary, 0)
	for _, r := range runs {
		if !r.Success {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].EndTime.After(out[j].EndTime)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// collectFailureClasses tallies the FailureClass field across every failed
// run and returns the counts sorted by Count desc (Class asc as tiebreaker).
func collectFailureClasses(runs []RunSummary) []FailureClassCount {
	counts := make(map[string]int)
	for _, r := range runs {
		if r.Success {
			continue
		}
		class := r.FailureClass
		if class == "" {
			class = FailureClassNoOutput
		}
		counts[class]++
	}
	out := make([]FailureClassCount, 0, len(counts))
	for k, v := range counts {
		out = append(out, FailureClassCount{Class: k, Count: v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Class < out[j].Class
	})
	return out
}

// collectByModel groups every run by its effective model and returns the
// per-model totals sorted by Runs desc (Model asc as tiebreaker). Runs with no
// recorded model bucket under ModelUnknown so pre-change sidecars still tally.
// The estimated cost uses the same lower-bound fallback as the report totals.
func collectByModel(runs []RunSummary) []ModelSummary {
	byModel := make(map[string]*ModelSummary)
	for _, r := range runs {
		model := r.Model
		if model == "" {
			model = ModelUnknown
		}
		agg, ok := byModel[model]
		if !ok {
			agg = &ModelSummary{Model: model}
			byModel[model] = agg
		}
		agg.Runs++
		if r.Success {
			agg.Successes++
		} else {
			agg.Failures++
		}
		agg.TotalCostUSD += r.CostUSD
		agg.EstimatedCostUSD += estimateCost(r)
		if r.ContextUsed > agg.PeakContextUsed {
			agg.PeakContextUsed = r.ContextUsed
		}
	}
	out := make([]ModelSummary, 0, len(byModel))
	for _, s := range byModel {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Runs != out[j].Runs {
			return out[i].Runs > out[j].Runs
		}
		return out[i].Model < out[j].Model
	})
	return out
}

// metaDirNumber extracts NNNN from a "NNNN.meta" directory name. Duplicated
// from status.go / internal/webui so the retro package stays standalone.
func metaDirNumber(name string) (int, bool) {
	if !strings.HasSuffix(name, metaSuffix) {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSuffix(name, metaSuffix))
	if err != nil {
		return 0, false
	}
	return n, true
}

// runStartFromName parses the timestamp encoded in a run-<ts>Z directory
// name. Mirrors internal/webui.runStartFromName.
func runStartFromName(name string) (time.Time, bool) {
	ts := strings.TrimSuffix(strings.TrimPrefix(name, runPrefix), "Z")
	t, err := time.ParseInLocation(runTimeLayout, ts, time.UTC)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// ParseSince parses the --since flag. Accepts:
//
//   - Go's time.ParseDuration syntax ("3h", "45m", "72h30m")
//   - "Nd" for N whole days (e.g. "3d")
//   - "Nw" for N whole weeks (e.g. "1w")
//
// The result is a duration; the caller subtracts it from Now to get the
// window boundary. An empty input returns the fallback duration so the CLI
// can defer to a documented default.
func ParseSince(s string, fallback time.Duration) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return fallback, nil
	}
	// Bare "Nd" / "Nw" — go 1.26 still does not parse days or weeks, so we
	// translate the two most common retro windows manually. Anything else
	// falls through to time.ParseDuration, which understands h/m/s/ms/us/ns.
	if len(s) > 1 {
		suffix := s[len(s)-1]
		if suffix == 'd' || suffix == 'w' {
			n, err := strconv.Atoi(s[:len(s)-1])
			if err == nil && n > 0 {
				unit := 24 * time.Hour
				if suffix == 'w' {
					unit = 7 * 24 * time.Hour
				}
				return time.Duration(n) * unit, nil
			}
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("parse --since %q: expected e.g. \"3d\", \"1w\" or a Go duration: %w", s, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("parse --since %q: window must be positive", s)
	}
	return d, nil
}

// stderrReadMax bounds how much of a run's stderr is read back for
// classification. Same byte budget as the loop runner's stderrTailMax so both
// classifiers see the same window. Unlike loop.stderrTailText this does not
// strip acpx's cosmetic session banner or drop a partial first line: neither
// carries a quota reset, so RateLimitLine reaches the same verdict either way,
// and the text is never quoted to a human from here.
const stderrReadMax = 16 * 1024

// readStderr returns the trailing stderrReadMax bytes of runDir's agent stderr,
// or "" when the file is absent, unreadable or empty.
func readStderr(runDir string) string {
	data, err := os.ReadFile(filepath.Join(runDir, agent.StderrFile))
	if err != nil {
		return ""
	}
	if len(data) > stderrReadMax {
		data = data[len(data)-stderrReadMax:]
	}
	return string(data)
}
