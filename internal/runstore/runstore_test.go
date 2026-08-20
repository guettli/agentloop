package runstore_test

import (
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/runstore"
	"github.com/guettli/agentloop/internal/runstore/runstoretest"
)

func TestFSConformance(t *testing.T) {
	runstoretest.RunConformance(t, func(t *testing.T) (runstore.RunStore, string) {
		return runstore.FS{}, t.TempDir()
	})
}

func TestParseBackend(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    runstore.Backend
		wantErr bool
	}{
		{"fs", runstore.BackendFS, false},
		{"grpc", runstore.BackendGRPC, false},
		{"", "", true},
		{"s3", "", true},
	} {
		got, err := runstore.ParseBackend(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseBackend(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseBackend(%q): %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("ParseBackend(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestNewGRPCNotImplemented(t *testing.T) {
	if _, err := runstore.New(runstore.BackendGRPC); err == nil {
		t.Fatal("New(grpc) = nil error, want not-implemented")
	}
	s, err := runstore.New(runstore.BackendFS)
	if err != nil {
		t.Fatalf("New(fs): %v", err)
	}
	if _, ok := s.(runstore.FS); !ok {
		t.Fatalf("New(fs) = %T, want runstore.FS", s)
	}
}

func TestRunRefPath(t *testing.T) {
	ref := runstore.RunRef{Loop: "demo", Issue: 42, RunTS: "20260820T203915.647177841Z"}
	want := "demo/issues/42/run-20260820T203915.647177841Z"
	if got := ref.Path(); got != want {
		t.Errorf("Path() = %q, want %q", got, want)
	}
}

func TestRunStampMatchesRunDirLayout(t *testing.T) {
	// The stamp must reproduce meta.Store.CreateRun's naming so a RunRef built
	// from a run's start time maps back onto the leader's run directory.
	ts := time.Date(2026, 8, 20, 20, 39, 15, 647177841, time.UTC)
	if got, want := runstore.RunStamp(ts), "20260820T203915.647177841Z"; got != want {
		t.Errorf("RunStamp = %q, want %q", got, want)
	}
}
