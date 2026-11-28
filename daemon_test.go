package main

import (
	"bytes"
	"context"
	"io"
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
	if s != nil {
		t.Errorf("want nil store on error, got %v", s)
	}
	if !strings.Contains(err.Error(), "CLICKHOUSE_DSN") {
		t.Errorf("error message should mention CLICKHOUSE_DSN, got %q", err.Error())
	}
}

// The OnRepoPush callback must record a push hint and queue exactly one tick.
// Wiring it to the wrong constructor would leave every layer's own tests green
// while the feature did nothing (issue #1224).
func TestNewRepoPushWakeRecordsHintAndQueuesTick(t *testing.T) {
	h := newTickHints()
	queued := 0
	wake := newRepoPushWake(h, func() { queued++ })

	wake("demo")

	if queued != 1 {
		t.Errorf("queueTick called %d times, want 1", queued)
	}
	drained, loopOnly := h.drain()
	if !loopOnly {
		t.Error("a push wake must be loop-scoped")
	}
	e := drained["demo"]
	if e == nil || !e.RepoTriggerOnly {
		t.Errorf("hint = %v, want RepoTriggerOnly", e)
	}
}

// TestDaemonPrebuildNeedsCacheRepo: --devcontainer-prebuild without
// --envbuilder-cache-repo fails at startup; there is no default repo (#1012).
func TestDaemonPrebuildNeedsCacheRepo(t *testing.T) {
	cmd := newDaemonCmd()
	cmd.SetArgs([]string{"--devcontainer-prebuild"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	err := cmd.ExecuteContext(context.Background())
	if err == nil || !strings.Contains(err.Error(), "--devcontainer-prebuild needs --envbuilder-cache-repo") {
		t.Fatalf("err = %v, want the missing cache repo error", err)
	}
	if err := validatePrebuildCacheRepo(true, "registry.example:5000/agentloop-devcontainer"); err != nil {
		t.Errorf("prebuild with a cache repo: %v", err)
	}
	if err := validatePrebuildCacheRepo(false, ""); err != nil {
		t.Errorf("no prebuild, no cache repo: %v", err)
	}
}
