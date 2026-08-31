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

// maxTranscriptCacheEntries bounds the transcript cache.
//
// Unlike resultCache (see resultcache.go), which the SSE poller drives across
// one entry per issue (~1000), the transcript is parsed only by the per-run
// detail page, so its working set is the handful of runs operators are looking
// at, not every issue. It is capped far lower because a Transcript is heavy:
// up to EntryCap (2000) entries, each carrying the tool-call input/output text.
// A Result is scalars plus one comment string; retaining thousands is tens of
// MB, but retaining thousands of full transcripts would not be.
const maxTranscriptCacheEntries = 256

type transcriptCacheEntry struct {
	size    int64
	modTime time.Time
	tr      agent.Transcript
	// used is the access counter at last hit, for LRU eviction.
	used uint64
}

// transcriptCache memoizes parsed agent Transcripts by the on-disk identity of
// the run's output file, mirroring resultCache.
//
// Why this is worth caching: the per-run detail page (GetRun) re-reads and
// re-parses runDir/output.json into the full ordered timeline on every request,
// and output.json runs to several MB. The SPA re-fetches the page while a run
// is watched, so the same bytes are parsed and thrown away repeatedly. Keyed on
// (size, mtime): a finished run's file never changes, so repeated views hit;
// a live run's file grows, so it re-parses — exactly the freshness callers
// expect, and identical to how resultCache behaves.
type transcriptCache struct {
	mu    sync.Mutex
	m     map[string]transcriptCacheEntry
	clock uint64 // monotonic access counter driving LRU
}

// readTranscript returns the parsed Transcript for runDir, reusing the previous
// parse when the output file has not changed.
//
// Any stat failure falls straight through to agent.ReadTranscript, so a
// non-local runstore or a vanished file behaves exactly as before.
func (d *Data) readTranscript(runDir string) (agent.Transcript, error) {
	path := filepath.Join(runDir, runstore.OutputFile)
	fi, statErr := os.Stat(path)
	if statErr != nil {
		return agent.ReadTranscript(runDir)
	}

	if hit, ok := d.transcripts.lookup(path, fi); ok {
		return hit, nil
	}
	tr, err := agent.ReadTranscript(runDir)
	if err != nil {
		return tr, err
	}
	d.transcripts.store(path, fi, tr)
	return tr, nil
}

func (c *transcriptCache) lookup(path string, fi os.FileInfo) (agent.Transcript, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[path]
	if !ok || e.size != fi.Size() || !e.modTime.Equal(fi.ModTime()) {
		return agent.Transcript{}, false
	}
	c.clock++
	e.used = c.clock
	c.m[path] = e
	return e.tr, true
}

func (c *transcriptCache) store(path string, fi os.FileInfo, tr agent.Transcript) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = make(map[string]transcriptCacheEntry)
	}
	if len(c.m) >= maxTranscriptCacheEntries {
		c.evictLocked()
	}
	c.clock++
	c.m[path] = transcriptCacheEntry{size: fi.Size(), modTime: fi.ModTime(), tr: tr, used: c.clock}
}

// evictLocked makes room by dropping the least recently used quarter. It
// mirrors resultCache.evictLocked: it never clears the whole map, so a working
// set near the cap degrades gracefully instead of collapsing into a permanent
// miss.
func (c *transcriptCache) evictLocked() {
	// Entries whose file is gone (pruned runs) are pure waste; take those first.
	for path := range c.m {
		if _, err := os.Stat(path); err != nil {
			delete(c.m, path)
		}
	}
	target := maxTranscriptCacheEntries * 3 / 4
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
