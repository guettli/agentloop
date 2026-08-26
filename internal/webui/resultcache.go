package webui

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/runstore"
)

// maxResultCacheEntries bounds the cache.
//
// It must comfortably exceed the working set, which is one entry per issue
// with a run: the poller reads every issue's latest run on every tick. The
// live deployment has 993 issue meta dirs, and the first version of this cache
// was capped at 512 -- so it filled, evicted, refilled and evicted again
// within a single tick, and essentially every lookup missed. Sizing this below
// the working set does not degrade the cache, it disables it.
//
// Entries are small (see resultCache), so headroom is cheap: 4096 entries of
// a few KB of comment text each is tens of MB.
const maxResultCacheEntries = 4096

type resultCacheEntry struct {
	size    int64
	modTime time.Time
	res     agent.Result
	// used is the access counter at last hit, for LRU eviction.
	used uint64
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
	mu    sync.Mutex
	m     map[string]resultCacheEntry
	clock uint64 // monotonic access counter driving LRU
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
	c.clock++
	e.used = c.clock
	c.m[path] = e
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
	c.clock++
	c.m[path] = resultCacheEntry{size: fi.Size(), modTime: fi.ModTime(), res: res, used: c.clock}
}

// evictLocked makes room by dropping the least recently used quarter.
//
// It deliberately does NOT clear the map. Clearing throws away the whole
// working set, so a working set near the cap collapses into a permanent miss
// rather than degrading -- which is exactly what the 512-entry version did
// against 993 issues.
func (c *resultCache) evictLocked() {
	// Entries whose file is gone (pruned runs) are pure waste; take those first.
	for path := range c.m {
		if _, err := os.Stat(path); err != nil {
			delete(c.m, path)
		}
	}
	target := maxResultCacheEntries * 3 / 4
	if len(c.m) <= target {
		return
	}
	used := make([]uint64, 0, len(c.m))
	for _, e := range c.m {
		used = append(used, e.used)
	}
	slices.Sort(used)
	cutoff := used[len(c.m)-target]
	for path, e := range c.m {
		if e.used <= cutoff {
			delete(c.m, path)
		}
	}
}
