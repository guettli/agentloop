package webui

import (
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/runstore"
)

// maxResultCacheEntries bounds the cache. The working set is one entry per
// issue with a run (the poller only ever reads each issue's latest run), so
// this is far above normal use; it exists so a long-lived daemon cannot grow
// without limit as runs accumulate.
const maxResultCacheEntries = 512

type resultCacheEntry struct {
	size    int64
	modTime time.Time
	res     agent.Result
}

// resultCache memoizes parsed agent Results by the on-disk identity of the
// run's output file.
//
// Why this is worth caching: the SSE Poller re-reads and re-parses every
// issue's latest run on every tick (5s), and output.json runs to several MB --
// ~2.2 GiB/s of allocation churn, 97.8% of everything the process allocated,
// and ~12% of the CPU of the whole fleet (issue #1193). Nearly every tick the
// bytes are identical and the parse is thrown away.
//
// Why caching the Result is cheap: Result is scalars plus the final comment
// text. The *input* is the multi-MB JSON-RPC stream. Retaining kilobytes
// avoids re-parsing megabytes.
//
// Deliberately keyed on (size, mtime) rather than time: the poller's other
// inputs stay live, so time-dependent fields (e.g. the sliding-window
// rate-limit count) are still recomputed every tick. This changes only how
// often the file is parsed, never what a caller observes.
type resultCache struct {
	mu sync.Mutex
	m  map[string]resultCacheEntry
}

// readResult returns the parsed Result for runDir, reusing the previous parse
// when the output file has not changed.
//
// Any stat failure falls straight through to agent.ReadResult, so a non-local
// runstore (the gRPC backend) or a vanished file behaves exactly as before.
func (d *Data) readResult(runDir string) (agent.Result, error) {
	path := filepath.Join(runDir, runstore.OutputFile)
	fi, statErr := os.Stat(path)
	if statErr != nil {
		return agent.ReadResult(runDir)
	}

	if hit, ok := d.results.lookup(path, fi); ok {
		return hit, nil
	}
	res, err := agent.ReadResult(runDir)
	if err != nil {
		return res, err
	}
	d.results.store(path, fi, res)
	return res, nil
}

func (c *resultCache) lookup(path string, fi os.FileInfo) (agent.Result, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[path]
	if !ok || e.size != fi.Size() || !e.modTime.Equal(fi.ModTime()) {
		return agent.Result{}, false
	}
	return e.res, true
}

func (c *resultCache) store(path string, fi os.FileInfo, res agent.Result) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = make(map[string]resultCacheEntry)
	}
	if len(c.m) >= maxResultCacheEntries {
		c.evictLocked()
	}
	c.m[path] = resultCacheEntry{size: fi.Size(), modTime: fi.ModTime(), res: res}
}

// evictLocked drops entries whose file is gone (pruned runs), and falls back to
// clearing outright if that frees nothing -- the next tick re-populates the
// working set, which is the safe direction to fail.
func (c *resultCache) evictLocked() {
	for path := range c.m {
		if _, err := os.Stat(path); err != nil {
			delete(c.m, path)
		}
	}
	if len(c.m) >= maxResultCacheEntries {
		clear(c.m)
	}
}
