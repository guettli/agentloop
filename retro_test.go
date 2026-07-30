package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/retro"
)

// runRetroCLI drives the retro command with fake argv so a positional-args
// regression is caught the same way runStatus catches it in status_test.
func runRetroCLI(args []string) error {
	cmd := newRetroCmd()
	cmd.SetArgs(args)
	return cmd.Execute()
}

func TestRunRetroRejectsPositional(t *testing.T) {
	if err := runRetroCLI([]string{"extra-arg"}); err == nil {
		t.Fatal("runRetro with positional args should error")
	}
}

// TestRunRetroTextOutput seeds a config DB and one run's on-disk state, then
// asserts runRetro walks the store, aggregates and renders the text form.
func TestRunRetroTextOutput(t *testing.T) {
	dbPath := seedConfigDB(t, "demo")
	dataDir := t.TempDir()

	now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
	metaDir := filepath.Join(dataDir, "demo", "issues", "42.meta")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runDir, err := meta.New(metaDir).CreateRun(now.Add(-2 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	// A successful run's minimal on-disk footprint: run-stats.json is enough
	// (output.json is not read on the success path).
	stats := `{"endTime":"` + now.Add(-90*time.Minute).UTC().Format(time.RFC3339Nano) +
		`","inputTokens":1000,"outputTokens":200,"costUSD":0.05,"contextUsed":40000,"success":true}`
	if err := os.WriteFile(filepath.Join(runDir, "run-stats.json"), []byte(stats), 0o644); err != nil {
		t.Fatal(err)
	}
	// A concurrent failed run whose output.json carries a real error message.
	failRunDir, err := meta.New(metaDir).CreateRun(now.Add(-30 * time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	failStats := `{"endTime":"` + now.Add(-25*time.Minute).UTC().Format(time.RFC3339Nano) +
		`","inputTokens":500,"outputTokens":10,"success":false}`
	if err := os.WriteFile(filepath.Join(failRunDir, "run-stats.json"), []byte(failStats), 0o644); err != nil {
		t.Fatal(err)
	}
	failOutput := `{"jsonrpc":"2.0","id":"1","error":{"message":"Internal error: overloaded","data":{"errorKind":"other"}}}` + "\n"
	if err := os.WriteFile(filepath.Join(failRunDir, agent.OutputFile), []byte(failOutput), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := retro.Options{Since: now.Add(-3 * 24 * time.Hour), Until: now}
	var buf bytes.Buffer
	if err := runRetro(context.Background(), &buf, dbPath, dataDir, opts, "text"); err != nil {
		t.Fatalf("runRetro: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"Retro window:",
		"Runs:       2",
		"Failure classes:",
		"demo#42",
		"overloaded",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("expected %q in output:\n%s", want, out)
		}
	}
}

// TestRunRetroJSONOutput asserts --format json emits a decodable envelope
// with the same aggregate numbers as the text form.
func TestRunRetroJSONOutput(t *testing.T) {
	dbPath := seedConfigDB(t, "demo")
	dataDir := t.TempDir()

	now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
	metaDir := filepath.Join(dataDir, "demo", "issues", "1.meta")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runDir, err := meta.New(metaDir).CreateRun(now.Add(-1 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	stats := `{"endTime":"` + now.Add(-30*time.Minute).UTC().Format(time.RFC3339Nano) +
		`","inputTokens":100,"outputTokens":10,"costUSD":0.01,"success":true}`
	if err := os.WriteFile(filepath.Join(runDir, "run-stats.json"), []byte(stats), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := retro.Options{Since: now.Add(-24 * time.Hour), Until: now}
	var buf bytes.Buffer
	if err := runRetro(context.Background(), &buf, dbPath, dataDir, opts, "json"); err != nil {
		t.Fatalf("runRetro: %v", err)
	}
	var got retro.Report
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("json decode: %v\n%s", err, buf.String())
	}
	if got.TotalRuns != 1 || got.Successes != 1 {
		t.Errorf("got %+v, want 1 run / 1 success", got)
	}
}

// TestRunRetroUnknownFormat asserts the CLI rejects a garbled --format value
// rather than silently defaulting.
func TestRunRetroUnknownFormat(t *testing.T) {
	dbPath := seedConfigDB(t, "demo")
	dataDir := t.TempDir()
	var buf bytes.Buffer
	err := runRetro(context.Background(), &buf,
		dbPath, dataDir,
		retro.Options{Since: time.Now().Add(-24 * time.Hour), Until: time.Now()},
		"yaml")
	if err == nil {
		t.Fatal("expected error on unknown --format")
	}
}

// A missing repo-data directory must be an error, not a report claiming the
// cluster did nothing: the empty summary is indistinguishable from a healthy
// idle window, which is how a wrong --repo-data went unnoticed. Issue #971.
func TestRunRetroMissingDataDirIsAnError(t *testing.T) {
	dbPath := seedConfigDB(t, "demo")
	missing := filepath.Join(t.TempDir(), "not-there")

	var buf bytes.Buffer
	err := runRetro(context.Background(), &buf, dbPath, missing, retro.Options{
		Since: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
		Until: time.Date(2026, 7, 30, 0, 0, 0, 0, time.UTC),
	}, "text")
	if err == nil {
		t.Fatalf("missing repo-data must error; got output=%q", buf.String())
	}
	if !strings.Contains(err.Error(), "does not exist") || !strings.Contains(err.Error(), "--repo-data") {
		t.Errorf("error should name the problem and the flag; got %v", err)
	}
	if buf.Len() != 0 {
		t.Errorf("no report should be written on error; got %q", buf.String())
	}
}

// A repo-data path that is a file rather than a directory is the same class of
// operator mistake and must fail the same way. Issue #971.
func TestRunRetroDataDirMustBeADirectory(t *testing.T) {
	dbPath := seedConfigDB(t, "demo")
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := runRetro(context.Background(), new(bytes.Buffer), dbPath, notADir, retro.Options{
		Since: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
		Until: time.Date(2026, 7, 30, 0, 0, 0, 0, time.UTC),
	}, "text")
	if err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("err = %v, want a 'not a directory' error", err)
	}
}
