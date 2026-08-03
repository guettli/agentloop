package retro

import (
	"fmt"
	"io"
	"strings"
	"time"
)

// maxErrorMessageWidth caps how much of a failure's error line the text
// formatter prints per row. Retros often surface the same long noisy line for
// dozens of runs; truncating keeps the report readable while the JSON dump
// still carries the whole message.
const maxErrorMessageWidth = 120

// FormatText renders the report as a human-facing plain-text digest — the
// output an operator sees when running `agentloop retro` interactively. The
// JSON encoder handles the machine-facing form.
func FormatText(w io.Writer, rep *Report) error {
	fw := &formatWriter{w: w}
	fw.printf("Retro window: %s → %s\n",
		formatTime(rep.Since), formatTime(rep.Until))
	fw.printf("  Runs:       %d  (success: %d, failure: %d)\n",
		rep.TotalRuns, rep.Successes, rep.Failures)
	fw.printf("  Tokens:     %d in / %d out\n",
		rep.TotalInputTokens, rep.TotalOutputTokens)
	fw.printf("  Cost (USD): recorded=%.4f  estimated=%.4f\n",
		rep.TotalCostUSD, rep.EstimatedCostUSD)
	fw.printf("  Peak ctx:   %d tokens (used)\n", rep.PeakContextUsed)

	if len(rep.FailureClasses) > 0 {
		fw.printf("\nFailure classes:\n")
		for _, fc := range rep.FailureClasses {
			fw.printf("  %-11s %d\n", fc.Class, fc.Count)
		}
	}

	if len(rep.ByModel) > 0 {
		fw.printf("\nBy model:\n")
		fw.printf("  %-28s %6s %6s %6s %10s %11s\n",
			"model", "runs", "ok", "fail", "peak-ctx", "cost(USD)")
		for _, ms := range rep.ByModel {
			fw.printf("  %-28s %6d %6d %6d %10d %11.4f\n",
				truncate(ms.Model, 28),
				ms.Runs, ms.Successes, ms.Failures,
				ms.PeakContextUsed, ms.EstimatedCostUSD)
		}
	}

	if len(rep.TopRetried) > 0 {
		fw.printf("\nTop retried issues:\n")
		fw.printf("  %-24s %6s %6s %6s\n", "loop/issue", "runs", "ok", "fail")
		for _, s := range rep.TopRetried {
			fw.printf("  %-24s %6d %6d %6d\n",
				fmt.Sprintf("%s#%d", s.Loop, s.Number),
				s.Runs, s.Successes, s.Failures)
		}
	}

	if len(rep.TopExpensive) > 0 {
		fw.printf("\nMost expensive successful runs:\n")
		fw.printf("  %-24s %-24s %-20s %10s %12s\n",
			"loop/issue", "run", "model", "cost(USD)", "tokens(in+out)")
		for _, r := range rep.TopExpensive {
			fw.printf("  %-24s %-24s %-20s %10.4f %12d\n",
				fmt.Sprintf("%s#%d", r.Loop, r.IssueNumber),
				shortenRun(r.RunName),
				modelLabel(r.Model),
				estimateCost(r),
				int64(r.InputTokens)+int64(r.OutputTokens))
		}
	}

	if len(rep.FailedRuns) > 0 {
		fw.printf("\nFailed runs (newest first):\n")
		for _, r := range rep.FailedRuns {
			fw.printf("  %s %s#%d [%s] %s\n",
				r.EndTime.UTC().Format(time.RFC3339),
				r.Loop, r.IssueNumber, r.FailureClass, modelLabel(r.Model))
			if r.ErrorMessage != "" {
				fw.printf("    %s\n", truncate(r.ErrorMessage, maxErrorMessageWidth))
			}
		}
	}

	if rep.TotalRuns == 0 {
		fw.printf("\n(no runs in window)\n")
	}
	return fw.err
}

// formatTime prints a UTC ISO timestamp; the zero value is rendered as "(open)"
// so a caller that leaves Options.Until unset gets a clear hint in the header.
func formatTime(t time.Time) string {
	if t.IsZero() {
		return "(open)"
	}
	return t.UTC().Format(time.RFC3339)
}

// shortenRun trims the run-<timestamp> prefix to a compact form fit for a
// terminal column. Runs sort chronologically, so callers who want the full
// name can still find it in the JSON dump.
func shortenRun(name string) string {
	trimmed := strings.TrimPrefix(name, runPrefix)
	// The dot-separated nanoseconds tail and trailing "Z" are noise in a
	// human summary — the date + wall-clock time is what an operator scans.
	if i := strings.IndexByte(trimmed, '.'); i > 0 {
		trimmed = trimmed[:i]
	}
	return runPrefix + strings.TrimSuffix(trimmed, "Z")
}

// modelLabel renders a run's model id for an inline table cell, substituting
// ModelUnknown when the sidecar recorded none so a blank column never reads as
// "no model ran" (issue #975).
func modelLabel(model string) string {
	if model == "" {
		return ModelUnknown
	}
	return truncate(model, 20)
}

// truncate returns s clipped to max runes with a trailing "…" when it had to
// be trimmed. Small widths (<= 3) return the raw prefix so a "…" alone does
// not shadow the whole content.
func truncate(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	if max <= 3 {
		return s[:max]
	}
	return s[:max-1] + "…"
}

// formatWriter mirrors status.go's statusWriter — a thin io.Writer wrapper
// that records the first error so the formatter reads sequentially.
type formatWriter struct {
	w   io.Writer
	err error
}

func (f *formatWriter) printf(format string, args ...any) {
	if f.err != nil {
		return
	}
	_, f.err = fmt.Fprintf(f.w, format, args...)
}
