// Package webui serves the AgentLoop Web UI.
//
// The UI is read-only with respect to agentloop state: it inspects loop/
// (config) and loop-data/ (runtime meta directories) but never moves labels
// or touches the issue tracker. Login uses WebAuthn (passkeys); a freshly
// registered passkey must be approved via the agentloop CLI before it can
// log in.
package webui

import (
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
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/meta"
)

// MetaSuffix mirrors internal/loop's NNNN.meta naming.
const MetaSuffix = ".meta"

// LoopView is one loops/REPO-NAME directory as the UI sees it.
type LoopView struct {
	Name    string
	RepoURL string
	Prompts []string
}

// IssueView is the on-disk state of one issue's NNNN.meta directory.
type IssueView struct {
	Number          int
	Prompt          string
	HasLock         bool
	LockLive        bool
	LockPID         int
	LockMatch       string
	LatestRun       string
	LatestRunStart  time.Time
	HasLatestRun    bool
	Result          *agent.Result
	RateLimitCount  int
	RateLimitMax    int
	RateLimitWindow time.Duration

	// IssueURL is the forge HTML URL for this issue (always set), built from
	// the loop's repoURL. The UI renders it so a reviewer can jump from the
	// row directly to the source-of-truth issue page on the forge.
	IssueURL string

	// PlanPRNumber / PlanPRURL are the plan PR (if one has been opened for
	// this issue). Read from per-issue meta written by the plan flow.
	PlanPRNumber int
	PlanPRURL    string

	// CodePRNumber / CodePRURL are the code PR (if one has been discovered
	// for this issue). Read from per-issue meta written by the loop when it
	// resolves the PR via Tracker.FindPRByBranchPrefix.
	CodePRNumber int
	CodePRURL    string
}

// IssueDetail extends IssueView with the full list of runs (for the per-issue
// page).
type IssueDetail struct {
	IssueView
	Runs []RunView
}

// RunView is one run-XXXX/ directory.
type RunView struct {
	Name   string
	Start  time.Time
	Result *agent.Result
}

// GlobalLockView is the state of the global agentloop.lock file.
type GlobalLockView struct {
	Held  bool
	Live  bool
	PID   int
	Match string
}

// Data is the read-only view of a running agentloop installation.
//
// All methods recompute from disk on each call so the UI always reflects the
// latest tick. With htmx polling this stays cheap (a few stat calls per page).
type Data struct {
	LoopDir string
	DataDir string

	// GlobalLockFile is the path to the global lock file, relative to nothing
	// (callers pass the full path so this package does not need to repeat
	// main's globalLockFile constant).
	GlobalLockFile string
}

// NewData constructs a Data with the conventional global-lock path.
func NewData(loopDir, dataDir string) *Data {
	return &Data{
		LoopDir:        loopDir,
		DataDir:        dataDir,
		GlobalLockFile: filepath.Join(dataDir, "agentloop.lock"),
	}
}

// Loops lists every loop directory under LoopDir.
func (d *Data) Loops() ([]LoopView, error) {
	configs, err := filepath.Glob(filepath.Join(d.LoopDir, "*", "config.yaml"))
	if err != nil {
		return nil, err
	}
	sort.Strings(configs)
	var out []LoopView
	for _, cfg := range configs {
		dir := filepath.Dir(cfg)
		l, err := config.LoadLoop(dir)
		if err != nil {
			// Skip broken loops rather than failing the whole page; the dashboard
			// is a debugging tool and one bad config should not blank the rest.
			out = append(out, LoopView{Name: filepath.Base(dir), RepoURL: "(invalid config)"})
			continue
		}
		names := make([]string, 0, len(l.Prompts))
		for _, p := range l.Prompts {
			names = append(names, p.Name)
		}
		out = append(out, LoopView{Name: l.Name, RepoURL: l.Config.RepoURL, Prompts: names})
	}
	return out, nil
}

// GlobalLock reads the global lock file.
func (d *Data) GlobalLock() (GlobalLockView, error) {
	info, ok, err := lock.Read(d.GlobalLockFile)
	if err != nil {
		return GlobalLockView{}, err
	}
	if !ok {
		return GlobalLockView{Held: false}, nil
	}
	return GlobalLockView{
		Held:  true,
		Live:  lock.Live(info),
		PID:   info.PID,
		Match: info.Match,
	}, nil
}

// FindLoop returns the loaded loop with this name, or os.ErrNotExist if it
// does not exist.
func (d *Data) FindLoop(name string) (*config.Loop, error) {
	dir := filepath.Join(d.LoopDir, name)
	if _, err := os.Stat(filepath.Join(dir, "config.yaml")); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fs.ErrNotExist
		}
		return nil, err
	}
	return config.LoadLoop(dir)
}

// Issues lists every NNNN.meta directory for the given loop.
func (d *Data) Issues(loopName string, now time.Time) ([]IssueView, error) {
	l, err := d.FindLoop(loopName)
	if err != nil {
		return nil, err
	}
	issuesDir := filepath.Join(d.DataDir, loopName, "issues")
	entries, err := os.ReadDir(issuesDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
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
	sort.Ints(nums)
	out := make([]IssueView, 0, len(nums))
	for _, n := range nums {
		v, err := d.readIssue(loopName, n, l.Config, now)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// Issue returns the detailed view of one issue including every run.
func (d *Data) Issue(loopName string, number int, now time.Time) (*IssueDetail, error) {
	l, err := d.FindLoop(loopName)
	if err != nil {
		return nil, err
	}
	metaDir := filepath.Join(d.DataDir, loopName, "issues", strconv.Itoa(number)+MetaSuffix)
	if _, err := os.Stat(metaDir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fs.ErrNotExist
		}
		return nil, err
	}
	base, err := d.readIssue(loopName, number, l.Config, now)
	if err != nil {
		return nil, err
	}
	store := meta.New(metaDir)
	starts, err := store.RunStarts()
	if err != nil {
		return nil, err
	}
	sort.Slice(starts, func(i, j int) bool { return starts[i].After(starts[j]) })
	runs := make([]RunView, 0, len(starts))
	for _, t := range starts {
		runDir := filepath.Join(metaDir, runDirName(t))
		var res *agent.Result
		if r, err := agent.ReadResult(runDir); err == nil {
			res = &r
		}
		runs = append(runs, RunView{Name: filepath.Base(runDir), Start: t, Result: res})
	}
	return &IssueDetail{IssueView: base, Runs: runs}, nil
}

func (d *Data) readIssue(loopName string, n int, cfg *config.Config, now time.Time) (IssueView, error) {
	metaDir := filepath.Join(d.DataDir, loopName, "issues", strconv.Itoa(n)+MetaSuffix)
	v := IssueView{
		Number:          n,
		RateLimitMax:    cfg.RateLimitMax,
		RateLimitWindow: cfg.RateLimitWindow,
		IssueURL:        issueURL(cfg.RepoURL, n),
	}
	if info, ok, err := lock.Read(filepath.Join(metaDir, "agent.lock")); err != nil {
		return v, err
	} else if ok {
		v.HasLock = true
		v.LockLive = lock.Live(info)
		v.LockPID = info.PID
		v.LockMatch = info.Match
	}
	store := meta.New(metaDir)
	if prompt, ok, err := store.Get("prompt"); err == nil && ok {
		v.Prompt = strings.TrimSpace(prompt)
	}
	if runDir, ok, err := store.LatestRunDir(); err == nil && ok {
		v.LatestRun = filepath.Base(runDir)
		if t, ok, err := store.LatestRunStart(); err == nil && ok {
			v.HasLatestRun = true
			v.LatestRunStart = t
		}
		if r, err := agent.ReadResult(runDir); err == nil {
			v.Result = &r
		}
	}
	if count, err := store.StartsWithin(cfg.RateLimitWindow, now); err == nil {
		v.RateLimitCount = count
	}
	// Per-issue meta keys recorded by internal/loop when it opens/discovers
	// the plan PR and the code PR. Hard-coded here (rather than imported)
	// so this read-only filesystem viewer stays decoupled from the loop
	// package; see internal/loop/locks.go for the authoritative names.
	v.PlanPRNumber, v.PlanPRURL = readPRMeta(store, "plan-pr-number", "plan-pr-url")
	v.CodePRNumber, v.CodePRURL = readPRMeta(store, "code-pr-number", "code-pr-url")
	return v, nil
}

// issueURL builds the forge HTML URL for an issue from a repo URL.
//
// GitHub is the only forge wired into internal/tracker today, so a path
// join is sufficient: repoURL is the HTML root (e.g.
// https://github.com/<owner>/<repo>) and the issue lives at
// repoURL/issues/<n>. A future forge would revisit this.
func issueURL(repoURL string, n int) string {
	if repoURL == "" {
		return ""
	}
	return fmt.Sprintf("%s/issues/%d", strings.TrimRight(repoURL, "/"), n)
}

// readPRMeta returns the PR number and URL stored under the given meta
// keys, or (0, "") when no PR has been recorded yet for this issue.
func readPRMeta(store *meta.Store, numberKey, urlKey string) (int, string) {
	numStr, ok, err := store.Get(numberKey)
	if err != nil || !ok || strings.TrimSpace(numStr) == "" {
		return 0, ""
	}
	num, err := strconv.Atoi(strings.TrimSpace(numStr))
	if err != nil {
		return 0, ""
	}
	url, _, _ := store.Get(urlKey)
	return num, strings.TrimSpace(url)
}

// metaDirNumber extracts NNNN from a "NNNN.meta" directory name.
func metaDirNumber(name string) (int, bool) {
	if !strings.HasSuffix(name, MetaSuffix) {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSuffix(name, MetaSuffix))
	if err != nil {
		return 0, false
	}
	return n, true
}

// runDirName reconstructs the run-XXXX directory name from its start time. It
// must match meta.Store.CreateRun: "run-" + UTC.Format(layout) + "Z".
func runDirName(t time.Time) string {
	return fmt.Sprintf("run-%sZ", t.UTC().Format("20060102T150405.000000000"))
}
