// Package modelusage meters the tokens that runs use through the daemon's
// model proxy (#1585 step 4). The proxy reads the Messages API's own usage
// numbers from each response it forwards; this package adds them up per run
// in a ledger file (runstore.ModelUsageFile) in the run's directory.
//
// The numbers come from the provider's responses as they pass the daemon, not
// from the worker: a worker can rewrite what it reports about itself
// (output.json, run-stats.json), but not what went through the proxy. This is
// the base for billing and spend caps.
package modelusage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/guettli/agentloop/internal/runstore"
)

// Usage is the token usage of one Messages API response, as the provider
// reported it.
type Usage struct {
	// Model is the model the provider answered with (message.model).
	Model                    string
	InputTokens              int64
	OutputTokens             int64
	CacheReadInputTokens     int64
	CacheCreationInputTokens int64
	// CacheCreation5m/1hInputTokens split CacheCreationInputTokens by cache
	// lifetime, which is priced differently. Zero when the provider does not
	// split it.
	CacheCreation5mInputTokens int64
	CacheCreation1hInputTokens int64
	// WebSearchRequests are server-side web searches, priced per search.
	WebSearchRequests int64
	// Incomplete is true when the response broke off before its final usage
	// (a stream that ended before message_delta). The provider may bill more
	// output than was seen.
	Incomplete bool
}

// Tokens are summed token counts.
type Tokens struct {
	Requests                 int64 `json:"requests"`
	IncompleteRequests       int64 `json:"incompleteRequests,omitempty"`
	InputTokens              int64 `json:"inputTokens"`
	OutputTokens             int64 `json:"outputTokens"`
	CacheReadInputTokens     int64 `json:"cacheReadInputTokens,omitempty"`
	CacheCreationInputTokens int64 `json:"cacheCreationInputTokens,omitempty"`
	// CacheCreation5m/1hInputTokens are parts of CacheCreationInputTokens.
	CacheCreation5mInputTokens int64 `json:"cacheCreation5mInputTokens,omitempty"`
	CacheCreation1hInputTokens int64 `json:"cacheCreation1hInputTokens,omitempty"`
	WebSearchRequests          int64 `json:"webSearchRequests,omitempty"`
}

func (t *Tokens) add(u Usage) {
	t.Requests++
	if u.Incomplete {
		t.IncompleteRequests++
	}
	t.InputTokens += u.InputTokens
	t.OutputTokens += u.OutputTokens
	t.CacheReadInputTokens += u.CacheReadInputTokens
	t.CacheCreationInputTokens += u.CacheCreationInputTokens
	t.CacheCreation5mInputTokens += u.CacheCreation5mInputTokens
	t.CacheCreation1hInputTokens += u.CacheCreation1hInputTokens
	t.WebSearchRequests += u.WebSearchRequests
}

// Ledger is the content of runstore.ModelUsageFile: a run's usage in total
// and per model. Version is bumped on an incompatible change.
type Ledger struct {
	Version   int               `json:"version"`
	Loop      string            `json:"loop"`
	Issue     int               `json:"issue"`
	RunTS     string            `json:"runTS"`
	Total     Tokens            `json:"total"`
	ByModel   map[string]Tokens `json:"byModel"`
	UpdatedAt time.Time         `json:"updatedAt"`
	// Reset is true when an unreadable ledger was moved aside and this one
	// started from zero: the totals miss what that one held.
	Reset bool `json:"reset,omitempty"`
}

// ledgerVersion is Ledger.Version as written by this code.
const ledgerVersion = 1

// unknownModel keys usage whose response named no model.
const unknownModel = "unknown"

// Putter writes a run's ledger file; runstore.FS and runstore.Mirrored do.
type Putter interface {
	PutModelUsage(runDir string, data []byte) error
}

// Recorder adds usage to the ledgers under a data directory. It serialises
// all updates: a run's subagents send requests in parallel, and each update
// reads, adds and rewrites the file. Reading the file every time (instead of
// keeping totals in memory) makes a daemon restart continue where the last
// one stopped and keeps no state for finished runs.
type Recorder struct {
	base  string
	store Putter
	now   func() time.Time
	mu    sync.Mutex
}

// NewRecorder returns a Recorder for the run directories under base (the
// daemon's data directory), writing through store.
func NewRecorder(base string, store Putter) *Recorder {
	return &Recorder{base: base, store: store, now: time.Now}
}

// Add adds u to the ledger of run ref. A ledger that cannot be read (cut
// short by a crash, or of an unknown version) is moved aside to
// model-usage.json.corrupt-<time>, and a new one is started with Reset set,
// so one bad file does not stop the metering of the rest of the run.
func (r *Recorder) Add(ref runstore.RunRef, u Usage) error {
	if err := ref.Validate(); err != nil {
		return err
	}
	dir := filepath.Join(r.base, filepath.FromSlash(ref.Path()))
	r.mu.Lock()
	defer r.mu.Unlock()
	l, readErr := Read(dir)
	if readErr != nil && !errors.Is(readErr, errUnreadable) {
		return readErr
	}
	var moveErr error
	if readErr != nil {
		l = Ledger{Version: ledgerVersion, ByModel: map[string]Tokens{}, Reset: true}
		cur := filepath.Join(dir, runstore.ModelUsageFile)
		moveErr = os.Rename(cur, cur+".corrupt-"+r.now().UTC().Format("20060102T150405.000000000Z"))
	}
	if l.Loop == "" {
		l.Loop, l.Issue, l.RunTS = ref.Loop, ref.Issue, ref.RunTS
	}
	model := u.Model
	if model == "" {
		model = unknownModel
	}
	l.Total.add(u)
	t := l.ByModel[model]
	t.add(u)
	l.ByModel[model] = t
	l.UpdatedAt = r.now().UTC()
	data, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	if err := r.store.PutModelUsage(dir, append(data, '\n')); err != nil {
		return err
	}
	// Still report the bad ledger: its usage is lost from the totals.
	return errors.Join(readErr, moveErr)
}

// errUnreadable marks a ledger file that exists but cannot be used.
var errUnreadable = errors.New("modelusage: unreadable ledger")

// Read returns the ledger in runDir. A run without one has an empty ledger.
func Read(runDir string) (Ledger, error) {
	l := Ledger{Version: ledgerVersion, ByModel: map[string]Tokens{}}
	data, err := os.ReadFile(filepath.Join(runDir, runstore.ModelUsageFile))
	if errors.Is(err, fs.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return l, err
	}
	if err := json.Unmarshal(data, &l); err != nil {
		return l, fmt.Errorf("%w: %s: %w", errUnreadable, runstore.ModelUsageFile, err)
	}
	if l.Version != ledgerVersion {
		return l, fmt.Errorf("%w: %s has version %d, want %d", errUnreadable, runstore.ModelUsageFile, l.Version, ledgerVersion)
	}
	if l.ByModel == nil {
		l.ByModel = map[string]Tokens{}
	}
	return l, nil
}
