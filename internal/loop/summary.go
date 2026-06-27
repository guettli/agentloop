package loop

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

	forges "github.com/git-pkgs/forge"
	"github.com/guettli/agentloop/internal/agent"
)

const (
	summaryDelimiter = "\n\n---\n---\n"
)

type runStats struct {
	EndTime      time.Time `json:"endTime"`
	InputTokens  int       `json:"inputTokens"`
	OutputTokens int       `json:"outputTokens"`
	Success      bool      `json:"success"`
	// TimedOut records that the run ended because the worker container was
	// killed mid-flight by the Job's activeDeadlineSeconds (issue #298).
	// When true, the per-issue summary renders Status="timed_out" so an
	// operator can tell a long task that was cut short apart from a generic
	// failure. Omitted from older stats files; absence is treated as "not a
	// timeout" (Status falls back to "failed").
	TimedOut bool `json:"timedOut,omitempty"`

	// Category coarsely names what failed for non-success runs (issue #496)
	// so a row in the per-issue summary table self-explains without a
	// scroll-through-comments hunt. One of:
	//   "agent:exit"        — the agent ran and exited unsuccessfully
	//   "agent:hung"        — the watchdog killed the agent for exceeding
	//                         its prompt-level Timeout
	//   "infra:pod-start"   — the worker Pod never reached the agent (Job
	//                         DeadlineExceeded before start, ImagePullBackOff,
	//                         FailedMount, Evicted, Unschedulable) — a row
	//                         with this category implies "agent never ran",
	//                         which is why tokens are 0
	//   "timeout:deadline"  — the worker container ran but was killed
	//                         mid-flight by the Job's activeDeadlineSeconds
	//                         (implies TimedOut=true)
	//   "external:closed"   — the issue was closed (or escalated externally)
	//                         while the agent was still running
	// Empty for successful runs and for runs whose category was not
	// classified (older stats files, classifier errors).
	Category string `json:"category,omitempty"`

	// Reason is a short token from the dispatcher's StartFailure (e.g.
	// "ImagePullBackOff", "DeadlineExceeded") that names *what* broke. It
	// is shown alongside Category in the summary table so the operator can
	// tell ImagePullBackOff from Evicted at a glance.
	Reason string `json:"reason,omitempty"`

	// Message is the human-readable diagnostic that was also posted to the
	// issue comment by handleInfraFailure/handleTimeout. It is persisted so
	// future renders (or a Web UI) can show the same wording inline without
	// having to parse the comment stream.
	Message string `json:"message,omitempty"`

	// RetryAttempt and MaxRetries describe one position in an infra/timeout
	// retry budget so consecutive non-success rows read as a single retried
	// incident rather than independent unexplained failures. Escalated
	// marks the row that exhausted the budget (no further retry happened).
	RetryAttempt int  `json:"retryAttempt,omitempty"`
	MaxRetries   int  `json:"maxRetries,omitempty"`
	Escalated    bool `json:"escalated,omitempty"`
}

// Coarse failure-category labels persisted in runStats.Category and surfaced
// in the per-issue Agentloop runs table (issue #496).
const (
	categoryAgentExit       = "agent:exit"
	categoryAgentHung       = "agent:hung"
	categoryInfraPodStart   = "infra:pod-start"
	categoryTimeoutDeadline = "timeout:deadline"
	categoryExternalClosed  = "external:closed"
)

type runSummary struct {
	Index        int
	StartTime    time.Time
	EndTime      time.Time
	Status       string
	InputTokens  int
	OutputTokens int
	HasTokens    bool
	Category     string
	Reason       string
	Message      string
	RetryAttempt int
	MaxRetries   int
	Escalated    bool
}

func writeRunStats(runDir string, res agent.Result, success bool, now time.Time) {
	stats := runStats{
		EndTime:      now,
		InputTokens:  res.InputTokens,
		OutputTokens: res.OutputTokens,
		Success:      success,
	}
	if !success {
		stats.Category = categoryAgentExit
	}
	saveRunStats(runDir, stats)
}

// writeRunStatsTimedOut records that the run ended because the worker was
// killed mid-flight by the Job's activeDeadlineSeconds (issue #298). The
// resulting per-issue summary shows Status="timed_out" instead of "failed",
// so an operator scanning the issue can tell a cut-short long task apart
// from a genuine agent failure. sf carries the dispatcher's diagnostic
// (Reason/Message) and attempt/max/escalated describe the timeout-retry
// budget position so consecutive timed_out rows read as one episode
// (issue #496).
func writeRunStatsTimedOut(runDir string, res agent.Result, sf agent.StartFailure, attempt, maxRetries int, escalated bool, now time.Time) {
	saveRunStats(runDir, runStats{
		EndTime:      now,
		InputTokens:  res.InputTokens,
		OutputTokens: res.OutputTokens,
		Success:      false,
		TimedOut:     true,
		Category:     categoryTimeoutDeadline,
		Reason:       sf.Reason,
		Message:      sf.Message,
		RetryAttempt: attempt,
		MaxRetries:   maxRetries,
		Escalated:    escalated,
	})
}

// writeRunStatsInfra records an infrastructure-side run failure: the worker
// Pod failed to start so the agent never ran. The resulting row carries
// Category="infra:pod-start" and the dispatcher's Reason/Message so an
// operator can tell a hung pod-start from a crashed agent without
// scrolling through comments (issue #496). attempt/max/escalated locate
// this row in the infra-retry budget.
func writeRunStatsInfra(runDir string, sf agent.StartFailure, attempt, maxRetries int, escalated bool, now time.Time) {
	saveRunStats(runDir, runStats{
		EndTime:      now,
		Success:      false,
		Category:     categoryInfraPodStart,
		Reason:       sf.Reason,
		Message:      sf.Message,
		RetryAttempt: attempt,
		MaxRetries:   maxRetries,
		Escalated:    escalated,
	})
}

// writeRunStatsHung records that the watchdog killed an agent that ran past
// its prompt-level Timeout. The hung category distinguishes this from a
// mid-flight Job timeout (timeout:deadline) and from a crashed agent
// (agent:exit), since neither cleanup path nor diagnostic comment is the
// same.
func writeRunStatsHung(runDir string, timeout time.Duration, now time.Time) {
	saveRunStats(runDir, runStats{
		EndTime:  now,
		Success:  false,
		Category: categoryAgentHung,
		Reason:   "Timeout",
		Message:  fmt.Sprintf("agent exceeded %s runtime budget", timeout),
	})
}

// writeRunStatsClosed records that an agent was killed because its issue
// was closed (or carried NeedSupervisor) while the agent was still running.
// The row reads as "external: closed" so an operator does not chase it as
// an agent crash.
func writeRunStatsClosed(runDir string, now time.Time) {
	saveRunStats(runDir, runStats{
		EndTime:  now,
		Success:  false,
		Category: categoryExternalClosed,
	})
}

// saveRunStats serialises stats to runDir/run-stats.json. Errors are
// intentionally swallowed: a stats write failure must not flip the run's
// outcome.
func saveRunStats(runDir string, stats runStats) {
	stats.EndTime = stats.EndTime.UTC()
	path := filepath.Join(runDir, "run-stats.json")
	if data, err := json.Marshal(stats); err == nil {
		_ = os.WriteFile(path, data, 0o644)
	}
}

func collectRuns(metaDir string, livePID int) ([]runSummary, error) {
	entries, err := os.ReadDir(metaDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var runs []runSummary
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "run-") {
			continue
		}
		ts := strings.TrimSuffix(strings.TrimPrefix(e.Name(), "run-"), "Z")
		start, err := time.ParseInLocation("20060102T150405.000000000", ts, time.UTC)
		if err != nil {
			continue
		}

		runDir := filepath.Join(metaDir, e.Name())
		statsPath := filepath.Join(runDir, "run-stats.json")
		statsData, err := os.ReadFile(statsPath)

		summary := runSummary{
			StartTime: start,
		}

		if err == nil {
			var stats runStats
			if json.Unmarshal(statsData, &stats) == nil {
				summary.EndTime = stats.EndTime
				summary.InputTokens = stats.InputTokens
				summary.OutputTokens = stats.OutputTokens
				summary.HasTokens = (stats.InputTokens > 0 || stats.OutputTokens > 0)
				summary.Category = stats.Category
				summary.Reason = stats.Reason
				summary.Message = stats.Message
				summary.RetryAttempt = stats.RetryAttempt
				summary.MaxRetries = stats.MaxRetries
				summary.Escalated = stats.Escalated
				switch {
				case stats.Success:
					summary.Status = "success"
				case stats.TimedOut:
					summary.Status = "timed_out"
				default:
					summary.Status = "failed"
				}
			}
		}

		if summary.Status == "" {
			if livePID > 0 && e.Name() == latestRunDirName(entries) {
				summary.Status = "running"
			} else {
				summary.Status = "incomplete"
			}
		}

		runs = append(runs, summary)
	}

	sort.Slice(runs, func(i, j int) bool {
		return runs[i].StartTime.Before(runs[j].StartTime)
	})

	for i := range runs {
		runs[i].Index = i + 1
	}

	return runs, nil
}

func latestRunDirName(entries []fs.DirEntry) string {
	latest := ""
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "run-") {
			continue
		}
		if e.Name() > latest {
			latest = e.Name()
		}
	}
	return latest
}

func formatNumber(n int) string {
	s := strconv.Itoa(n)
	var parts []string
	for len(s) > 0 {
		if len(s) > 3 {
			parts = append([]string{s[len(s)-3:]}, parts...)
			s = s[:len(s)-3]
		} else {
			parts = append([]string{s}, parts...)
			break
		}
	}
	return strings.Join(parts, " ")
}

func renderSummarySection(runs []runSummary, rateLimitNote string) string {
	var sb strings.Builder
	sb.WriteString("<!-- agentloop-summary -->\n")
	if rateLimitNote != "" {
		sb.WriteString(rateLimitNote)
		sb.WriteString("\n")
	}
	sb.WriteString("**Agentloop runs**\n")
	sb.WriteString("| # | Started (UTC) | Ended (UTC) | Status | Tokens in | Tokens out | Detail |\n")
	sb.WriteString("|---|---------------------|---------------------|---------|-----------|------------|--------|\n")

	for _, run := range runs {
		startStr := run.StartTime.UTC().Format("2006-01-02 15:04:05")
		endStr := "—"
		if !run.EndTime.IsZero() {
			endStr = run.EndTime.UTC().Format("2006-01-02 15:04:05")
		}
		tokensIn := "—"
		tokensOut := "—"
		if run.HasTokens {
			tokensIn = formatNumber(run.InputTokens)
			tokensOut = formatNumber(run.OutputTokens)
		}
		detail := renderRunDetail(run)
		if detail == "" {
			detail = "—"
		}
		fmt.Fprintf(&sb, "| %d | %s | %s | %s | %s | %s | %s |\n",
			run.Index, startStr, endStr, run.Status, tokensIn, tokensOut, detail)
	}
	return sb.String()
}

// renderRunDetail builds the human-readable Detail-column annotation for one
// row in the per-issue Agentloop runs table (issue #496). It combines the
// coarse Category ("infra: pod-start"), the dispatcher's Reason
// ("ImagePullBackOff") and the infra/timeout-retry position
// ("retry 2/4" or "escalated 4/4") so four consecutive failed rows read as
// one retried-then-escalated incident instead of a mysterious hang. Returns
// "" for success rows and rows missing a category (older stats files), so
// the caller can substitute an em-dash placeholder.
func renderRunDetail(run runSummary) string {
	if run.Category == "" {
		return ""
	}
	display := strings.Replace(run.Category, ":", ": ", 1)
	var extras []string
	if run.Reason != "" {
		extras = append(extras, run.Reason)
	}
	switch {
	case run.Escalated && run.MaxRetries > 0:
		extras = append(extras, fmt.Sprintf("escalated %d/%d", run.RetryAttempt, run.MaxRetries))
	case run.RetryAttempt > 0 && run.MaxRetries > 0:
		extras = append(extras, fmt.Sprintf("retry %d/%d", run.RetryAttempt, run.MaxRetries))
	}
	if len(extras) == 0 {
		return display
	}
	return display + " (" + strings.Join(extras, "; ") + ")"
}

// renderForgeRateLimitNote returns a one-line indicator for the agentloop
// summary block when the issue is currently waiting on a GitHub API rate-limit
// cooldown (issue #486). The reset timestamp is stored under
// forgeRateLimitUntilKey by noteForgeRateLimit; an absent, unparseable or
// already-expired value returns "" (and the stale key is deleted so the next
// refresh removes the line). The line embeds an HTML marker so this block can
// be located inside the managed summary section without re-parsing the table.
func (r *Runner) renderForgeRateLimitNote(issueNumber int, now time.Time) string {
	st := r.store(issueNumber)
	v, ok, err := st.Get(forgeRateLimitUntilKey)
	if err != nil || !ok {
		return ""
	}
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	until, err := time.Parse(time.RFC3339, v)
	if err != nil || !until.After(now) {
		_ = st.Delete(forgeRateLimitUntilKey)
		return ""
	}
	return fmt.Sprintf(
		"<!-- agentloop-forge-ratelimit -->\n> ⏸ Waiting on GitHub API rate limit; resumes at %s.",
		until.UTC().Format("2006-01-02 15:04:05 UTC"))
}

func (r *Runner) updateIssueSummary(ctx context.Context, issue forges.Issue) error {
	info, live, _ := r.isHeldLive(r.lockPath(issue.Number))
	livePID := 0
	if live {
		livePID = info.PID
	}

	runs, err := collectRuns(r.metaDir(issue.Number), livePID)
	if err != nil {
		return err
	}
	rateLimitNote := r.renderForgeRateLimitNote(issue.Number, r.now())
	if len(runs) == 0 && rateLimitNote == "" {
		return nil
	}

	userBody := issue.Body
	if idx := strings.Index(userBody, summaryDelimiter); idx >= 0 {
		userBody = userBody[:idx]
	}

	userBody = forceTopManagedSection(userBody, uiLinkMarker, renderUILinkSection(r.Loop.Name, issue.Number))

	newBody := userBody + summaryDelimiter + renderSummarySection(runs, rateLimitNote)
	if newBody == issue.Body {
		return nil
	}
	return r.Tracker.UpdateIssueBody(ctx, issue.Number, newBody)
}
