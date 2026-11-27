package modelusage_test

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/guettli/agentloop/internal/modelusage"
	"github.com/guettli/agentloop/internal/runstore"
)

func newRun(t *testing.T) (string, runstore.RunRef, string) {
	t.Helper()
	base := t.TempDir()
	ref := runstore.RunRef{Loop: "acme", Issue: 7, RunTS: "20261127T100000.000000000Z"}
	dir := filepath.Join(base, filepath.FromSlash(ref.Path()))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return base, ref, dir
}

func TestRecorderSumsPerRunAndModel(t *testing.T) {
	base, ref, dir := newRun(t)
	rec := modelusage.NewRecorder(base, runstore.FS{})
	adds := []modelusage.Usage{
		{Model: "opus", InputTokens: 10, OutputTokens: 100, CacheReadInputTokens: 1000, CacheCreationInputTokens: 5},
		{Model: "opus", InputTokens: 1, OutputTokens: 2, Incomplete: true},
		{Model: "haiku", InputTokens: 3, OutputTokens: 4},
		{InputTokens: 1},
	}
	for _, u := range adds {
		if err := rec.Add(ref, u); err != nil {
			t.Fatal(err)
		}
	}
	l, err := modelusage.Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if l.Loop != "acme" || l.Issue != 7 || l.RunTS != ref.RunTS || l.UpdatedAt.IsZero() {
		t.Errorf("ledger header = %+v", l)
	}
	wantTotal := modelusage.Tokens{Requests: 4, IncompleteRequests: 1, InputTokens: 15, OutputTokens: 106,
		CacheReadInputTokens: 1000, CacheCreationInputTokens: 5}
	if l.Total != wantTotal {
		t.Errorf("total = %+v, want %+v", l.Total, wantTotal)
	}
	if got := l.ByModel["opus"]; got.Requests != 2 || got.OutputTokens != 102 {
		t.Errorf("opus = %+v", got)
	}
	if got := l.ByModel["haiku"]; got.Requests != 1 || got.InputTokens != 3 {
		t.Errorf("haiku = %+v", got)
	}
	if got := l.ByModel["unknown"]; got.Requests != 1 {
		t.Errorf("a response without a model must be booked as unknown, got %+v", l.ByModel)
	}
}

func TestRecorderContinuesAfterRestart(t *testing.T) {
	base, ref, dir := newRun(t)
	for range 2 {
		// A new Recorder (a restarted daemon) reads the ledger from disk.
		if err := modelusage.NewRecorder(base, runstore.FS{}).Add(ref, modelusage.Usage{Model: "m", OutputTokens: 5}); err != nil {
			t.Fatal(err)
		}
	}
	l, err := modelusage.Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if l.Total.Requests != 2 || l.Total.OutputTokens != 10 {
		t.Errorf("total = %+v, want 2 requests, 10 output tokens", l.Total)
	}
}

func TestRecorderParallelAdds(t *testing.T) {
	base, ref, dir := newRun(t)
	rec := modelusage.NewRecorder(base, runstore.FS{})
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if err := rec.Add(ref, modelusage.Usage{Model: "m", InputTokens: 1}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	l, err := modelusage.Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if l.Total.Requests != 20 || l.Total.InputTokens != 20 {
		t.Errorf("total = %+v, want 20 requests: parallel adds must not lose an update", l.Total)
	}
}

func TestRecorderRejectsBadRef(t *testing.T) {
	base, _, _ := newRun(t)
	rec := modelusage.NewRecorder(base, runstore.FS{})
	if err := rec.Add(runstore.RunRef{Loop: "acme", Issue: 7, RunTS: "../../x"}, modelusage.Usage{InputTokens: 1}); err == nil {
		t.Fatal("a RunTS with .. must be refused")
	}
}

func TestReadMissingAndBadLedger(t *testing.T) {
	_, _, dir := newRun(t)
	l, err := modelusage.Read(dir)
	if err != nil || l.Total.Requests != 0 {
		t.Fatalf("missing ledger: %+v, %v; want empty, nil", l, err)
	}
	if err := os.WriteFile(filepath.Join(dir, runstore.ModelUsageFile), []byte(`{"version":99}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := modelusage.Read(dir); err == nil {
		t.Fatal("a ledger of an unknown version must not be read as an empty one")
	}
}

func TestRecorderStartsOverAfterCorruptLedger(t *testing.T) {
	base, ref, dir := newRun(t)
	// A ledger cut short, e.g. by a crash.
	if err := os.WriteFile(filepath.Join(dir, runstore.ModelUsageFile), []byte(`{"version":1,"tot`), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := modelusage.NewRecorder(base, runstore.FS{})
	if err := rec.Add(ref, modelusage.Usage{Model: "m", InputTokens: 1}); err == nil {
		t.Error("want the bad ledger reported")
	}
	if err := rec.Add(ref, modelusage.Usage{Model: "m", InputTokens: 2}); err != nil {
		t.Fatalf("the run must be metered again after the reset: %v", err)
	}
	l, err := modelusage.Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !l.Reset || l.Total.Requests != 2 || l.Total.InputTokens != 3 {
		t.Errorf("ledger = %+v, want reset with 2 requests", l)
	}
	aside, _ := filepath.Glob(filepath.Join(dir, runstore.ModelUsageFile+".corrupt-*"))
	if len(aside) != 1 {
		t.Errorf("the bad ledger was not kept aside: %v", aside)
	}
}
