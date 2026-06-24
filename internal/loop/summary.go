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
}

type runSummary struct {
	Index        int
	StartTime    time.Time
	EndTime      time.Time
	Status       string
	InputTokens  int
	OutputTokens int
	HasTokens    bool
}

func writeRunStats(runDir string, res agent.Result, success bool, now time.Time) {
	stats := runStats{
		EndTime:      now.UTC(),
		InputTokens:  res.InputTokens,
		OutputTokens: res.OutputTokens,
		Success:      success,
	}
	path := filepath.Join(runDir, "run-stats.json")
	if data, err := json.Marshal(stats); err == nil {
		_ = os.WriteFile(path, data, 0o644)
	}
}

// writeRunStatsTimedOut records that the run ended because the worker was
// killed mid-flight by the Job's activeDeadlineSeconds (issue #298). The
// resulting per-issue summary shows Status="timed_out" instead of "failed",
// so an operator scanning the issue can tell a cut-short long task apart
// from a genuine agent failure.
func writeRunStatsTimedOut(runDir string, res agent.Result, now time.Time) {
	stats := runStats{
		EndTime:      now.UTC(),
		InputTokens:  res.InputTokens,
		OutputTokens: res.OutputTokens,
		Success:      false,
		TimedOut:     true,
	}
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
	sb.WriteString("| # | Started (UTC) | Ended (UTC) | Status | Tokens in | Tokens out |\n")
	sb.WriteString("|---|---------------------|---------------------|---------|-----------|------------|\n")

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
		fmt.Fprintf(&sb, "| %d | %s | %s | %s | %s | %s |\n",
			run.Index, startStr, endStr, run.Status, tokensIn, tokensOut)
	}
	return sb.String()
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

	userBody = prependManagedSection(userBody, uiLinkMarker, renderUILinkSection(r.Loop.Name, issue.Number))

	newBody := userBody + summaryDelimiter + renderSummarySection(runs, rateLimitNote)
	if newBody == issue.Body {
		return nil
	}
	return r.Tracker.UpdateIssueBody(ctx, issue.Number, newBody)
}
