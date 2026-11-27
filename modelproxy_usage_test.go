package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/metrics"
	"github.com/guettli/agentloop/internal/modelusage"
	"github.com/guettli/agentloop/internal/runstore"
)

func TestModelUsageSinkWritesRunLedger(t *testing.T) {
	base := t.TempDir()
	ref := runstore.RunRef{Loop: "acme", Issue: 7, RunTS: "20261127T100000.000000000Z"}
	dir := filepath.Join(base, filepath.FromSlash(ref.Path()))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	sink := modelUsageSink(base, runstore.FS{}, metrics.NewRegistry())
	pc := runstore.PodCaller{Pod: "w-1", Loop: ref.Loop, Issue: ref.Issue, RunTS: ref.RunTS}
	sink(context.Background(), pc, modelusage.Usage{Model: "m", InputTokens: 3, OutputTokens: 4})
	// A Pod from before the leader recorded its run has no RunTS: metered per
	// loop only, no ledger anywhere.
	sink(context.Background(), runstore.PodCaller{Pod: "w-0", Loop: "acme", Issue: 7}, modelusage.Usage{InputTokens: 100})

	// The ledger is written in the background.
	var l modelusage.Ledger
	deadline := time.Now().Add(5 * time.Second)
	for {
		var err error
		l, err = modelusage.Read(dir)
		if err != nil {
			t.Fatal(err)
		}
		if l.Total.Requests > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if l.Total.Requests != 1 || l.Total.InputTokens != 3 || l.Total.OutputTokens != 4 {
		t.Errorf("ledger total = %+v, want the one request of the run", l.Total)
	}
}
