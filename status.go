package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/meta"
)

// metaSuffix mirrors internal/loop's NNNN.meta naming. Duplicated here (rather
// than exported) so the status command stays self-contained: a read-only
// inspector with no other coupling to the loop runner.
const metaSuffix = ".meta"

// newStatusCmd implements: agentloop status [--loop-dir dir] [--loop-data dir]
func newStatusCmd() *cobra.Command {
	var loopDir, dataDir string
	cmd := &cobra.Command{
		Use:           "status",
		Short:         "Report on-disk state of every loop (read-only)",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			resolvedData, err := resolveDataDir(loopDir, dataDir)
			if err != nil {
				return err
			}
			return printStatus(os.Stdout, loopDir, resolvedData, time.Now())
		},
	}
	cmd.Flags().StringVar(&loopDir, "loop-dir", "loop", "path to the (git-tracked) config directory")
	cmd.Flags().StringVar(&dataDir, "loop-data", "", "path to the runtime data directory; default: "+dataDirFlagHelp)
	return cmd
}

// runStatus lets tests exercise the status command without constructing the
// full root command tree.
func runStatus(args []string) error {
	cmd := newStatusCmd()
	cmd.SetArgs(args)
	return cmd.Execute()
}

// printStatus walks every loop/*/config.yaml and reports the on-disk state of
// its per-issue meta directories. It does not contact the tracker, so it works
// offline and never modifies anything.
func printStatus(w io.Writer, loopDir, dataDir string, now time.Time) error {
	configs, err := filepath.Glob(filepath.Join(loopDir, "*", "config.yaml"))
	if err != nil {
		return err
	}
	sw := &statusWriter{w: w}
	if len(configs) == 0 {
		sw.printf("no loops found in %s\n", loopDir)
		return sw.err
	}
	sort.Strings(configs)

	// The global lock is a single file under loop-data/, not per-loop, so it is
	// reported once at the top.
	printGlobalLock(sw, filepath.Join(dataDir, globalLockFile))

	for i, cfgPath := range configs {
		if i > 0 {
			sw.printf("\n")
		}
		name := filepath.Base(filepath.Dir(cfgPath))
		sw.printf("Loop: %s\n", name)
		printLoopCooldown(sw, filepath.Join(dataDir, name, "cooldown.json"), now)
		printLoopStatus(sw, filepath.Join(dataDir, name, "issues"), now)
	}
	return sw.err
}

// printLoopCooldown surfaces the loop-wide Anthropic-quota wait set by
// finishOne when an agent run hit the rate limit (issue #126). The file is
// absent in the common case and the line is then suppressed; a wait whose
// reset time has already passed is reported as such so an operator can tell
// "still pausing" from "ready to resume on the next tick".
func printLoopCooldown(sw *statusWriter, path string, now time.Time) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		sw.printf("  Cooldown: error reading %s: %v\n", path, err)
		return
	}
	var cd struct {
		Until time.Time `json:"until"`
	}
	if err := json.Unmarshal(data, &cd); err != nil {
		sw.printf("  Cooldown: error parsing %s: %v\n", path, err)
		return
	}
	if cd.Until.IsZero() {
		return
	}
	until := cd.Until.UTC()
	if now.Before(until) {
		sw.printf("  Cooldown: rate-limited until %s (in %s)\n",
			until.Format(time.RFC3339), until.Sub(now).Round(time.Second))
		return
	}
	sw.printf("  Cooldown: expired at %s (ready to resume)\n", until.Format(time.RFC3339))
}

// statusWriter is a thin wrapper that records the first write error so the
// printing helpers can stay readable. A stdout write almost never fails, but
// the linter requires us to handle the error path; threading it through every
// helper would obscure the formatting logic.
type statusWriter struct {
	w   io.Writer
	err error
}

func (s *statusWriter) printf(format string, args ...any) {
	if s.err != nil {
		return
	}
	_, s.err = fmt.Fprintf(s.w, format, args...)
}

func printGlobalLock(sw *statusWriter, path string) {
	info, ok, err := lock.Read(path)
	if err != nil {
		sw.printf("Global lock: error reading %s: %v\n\n", path, err)
		return
	}
	if !ok {
		sw.printf("Global lock: free\n\n")
		return
	}
	state := "stale"
	if lock.Live(info) {
		state = "live"
	}
	sw.printf("Global lock: %s (PID %d, match %q)\n\n", state, info.PID, info.Match)
}

// printLoopStatus lists every NNNN.meta directory under issuesDir and reports
// its lock, latest run and rate-limit state. Issues are sorted by number.
func printLoopStatus(sw *statusWriter, issuesDir string, now time.Time) {
	entries, err := os.ReadDir(issuesDir)
	if err != nil {
		if os.IsNotExist(err) {
			sw.printf("  (no runtime data yet)\n")
			return
		}
		sw.printf("  error reading %s: %v\n", issuesDir, err)
		return
	}
	var nums []int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		n, ok := metaDirNumber(e.Name())
		if !ok {
			continue
		}
		nums = append(nums, n)
	}
	if len(nums) == 0 {
		sw.printf("  (no per-issue state)\n")
		return
	}
	sort.Ints(nums)
	for _, n := range nums {
		metaDir := filepath.Join(issuesDir, strconv.Itoa(n)+metaSuffix)
		printIssueStatus(sw, n, metaDir, now)
	}
}

// printIssueStatus reports one issue's on-disk state: lock liveness, the
// owning prompt (if recorded), the latest run directory and parsed result, and
// the per-issue rate-limit count over the last hour.
func printIssueStatus(sw *statusWriter, n int, metaDir string, now time.Time) {
	sw.printf("  Issue #%d\n", n)

	printIssueLock(sw, filepath.Join(metaDir, "agent.lock"))

	store := meta.New(metaDir)
	if prompt, ok, err := store.Get("prompt"); err == nil && ok && prompt != "" {
		sw.printf("    Prompt: %s\n", prompt)
	}

	printLatestRun(sw, store, now)

	count, err := store.StartsWithin(meta.DefaultRateLimitWindow, now)
	if err != nil {
		sw.printf("    Rate limit: error: %v\n", err)
	} else {
		sw.printf("    Rate limit: %d/%d in last hour\n", count, meta.DefaultRateLimitMax)
	}
}

func printIssueLock(sw *statusWriter, path string) {
	info, ok, err := lock.Read(path)
	if err != nil {
		sw.printf("    Lock: error: %v\n", err)
		return
	}
	if !ok {
		sw.printf("    Lock: (none)\n")
		return
	}
	state := "stale"
	if lock.Live(info) {
		state = "live"
	}
	sw.printf("    Lock: %s (PID %d, match %q)\n", state, info.PID, info.Match)
}

func printLatestRun(sw *statusWriter, store *meta.Store, now time.Time) {
	runDir, ok, err := store.LatestRunDir()
	if err != nil {
		sw.printf("    Latest run: error: %v\n", err)
		return
	}
	if !ok {
		sw.printf("    Latest run: (none)\n")
		return
	}
	started, ok, err := store.LatestRunStart()
	if err != nil || !ok {
		sw.printf("    Latest run: %s\n", filepath.Base(runDir))
	} else {
		sw.printf("    Latest run: %s (started %s ago)\n",
			filepath.Base(runDir), now.Sub(started).Round(time.Second))
	}
	res, err := agent.ReadResult(runDir)
	if err != nil {
		sw.printf("      Result: not available (%v)\n", err)
		return
	}
	sw.printf("      Result: %s\n", formatResult(res))
}

// formatResult is a compact one-line summary of an agent.Result for the status
// listing. The full result lives in run-XXXX/output.json for deeper debugging.
func formatResult(res agent.Result) string {
	var parts []string
	if res.Success {
		parts = append(parts, "success")
	} else {
		parts = append(parts, "incomplete")
	}
	if res.StopReason != "" {
		parts = append(parts, fmt.Sprintf("stopReason=%q", res.StopReason))
	}
	if res.Route != "" {
		parts = append(parts, fmt.Sprintf("route=%q", res.Route))
	}
	if res.ErrorMessage != "" {
		parts = append(parts, fmt.Sprintf("error=%q", res.ErrorMessage))
	}
	return strings.Join(parts, " ")
}

// metaDirNumber extracts NNNN from a "NNNN.meta" directory name. The bool is
// false for any other name. Mirrors internal/loop's helper of the same shape.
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
