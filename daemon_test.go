package main

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/buildinfo"
)

// TestLogStartupBuildInfoEmitsOneLine pins the daemon's startup banner:
// exactly one log line, prefixed so it is greppable, carrying the same string
// the `version` subcommand prints.
func TestLogStartupBuildInfoEmitsOneLine(t *testing.T) {
	var buf bytes.Buffer
	prevOut := log.Writer()
	prevFlags := log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})

	logStartupBuildInfo()

	got := buf.String()
	// Post-slog-migration the banner is a structured record: a static "starting"
	// message, the component that is starting, and the build string as an attr.
	for _, want := range []string{"starting", "component=daemon", buildinfo.Get().String()} {
		if !strings.Contains(got, want) {
			t.Fatalf("startup log missing %q\n got: %q", want, got)
		}
	}
	if n := strings.Count(got, "\n"); n != 1 {
		t.Fatalf("expected exactly one log line, got %d", n)
	}
}

// TestOpenOTelStoreRequiresDSN pins the env-var behaviour for the CI viewer
// backend. Issue #646 removed the "empty DSN silently disables the viewer"
// fallback: agentloop now depends on the otelhouse ClickHouse infra, so an
// unset CLICKHOUSE_DSN must be a hard startup failure. A non-empty DSN is
// exercised end-to-end in the otelhouseview library's ClickHouse tests
// (CLICKHOUSE_TEST_DSN gated).
func TestOpenOTelStoreRequiresDSN(t *testing.T) {
	s, err := openOTelStore(context.Background(), "")
	if err == nil {
		t.Fatal("want error when CLICKHOUSE_DSN is empty, got nil")
	}
	if s.ClickHouseStore != nil {
		t.Errorf("want zero store on error, got %v", s)
	}
	if !strings.Contains(err.Error(), "CLICKHOUSE_DSN") {
		t.Errorf("error message should mention CLICKHOUSE_DSN, got %q", err.Error())
	}
}
