package loop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/agent"
)

// TestStripAcpxSessionBannerRemovesEveryStatus documents the exact banner
// shapes acpx prints before every prompt — successful or not — so an
// escalation quoted from stderr never presents a healthy-run status line as
// evidence of a failure (issue #815, and the earlier misdiagnosis in #801).
// The banner's trailing "·"-separated field is the SessionConnectionStatus,
// which since acpx v0.13.0 (openclaw/acpx#444) is only ever "connected" or the
// cold-start "agent starting"; anything else on the same line must survive.
func TestStripAcpxSessionBannerRemovesEveryStatus(t *testing.T) {
	in := "[acpx] session agentloop-agentloop-issue-807-g3 (b3b30f91-7cb3-4133-be3e-c2e4269addcd) · /data/issues/807 · agent starting\n" +
		"[acpx] session agentloop-agentloop-issue-807-g3 (b3b30f91) · agent starting\n" +
		"[acpx] session x (u) · /cwd · connected\n" +
		"EPERM: chmod /home/agentloop/.acpx/queues/foo failed\n"
	got := stripAcpxSessionBanner(in)
	if strings.Contains(got, "· connected") {
		t.Errorf("banner with 'connected' status survived: %q", got)
	}
	if strings.Contains(got, "agent starting") {
		t.Errorf("banner with 'agent starting' survived: %q", got)
	}
	if !strings.Contains(got, "EPERM: chmod") {
		t.Errorf("real diagnostic line was stripped: %q", got)
	}
}

// TestStripAcpxSessionBannerLeavesLegacyReconnectWording pins the v0.13.0
// change (openclaw/acpx#444, issue #984): acpx renamed the cold-start status
// from "agent needs reconnect" to "agent starting", and we pin 0.13.0, so the
// stripper no longer recognises the legacy wording. Should an old acpx build
// ever emit it the line just survives as ordinary stderr — it is no longer
// matched as an auth signal either (see agent.authErrorRE), so it cannot
// re-trigger the #801 misdiagnosis.
func TestStripAcpxSessionBannerLeavesLegacyReconnectWording(t *testing.T) {
	in := "[acpx] session x (u) · /cwd · agent needs reconnect\n"
	if got := stripAcpxSessionBanner(in); !strings.Contains(got, "needs reconnect") {
		t.Errorf("legacy 'needs reconnect' banner should no longer be stripped, got: %q", got)
	}
}

// TestStripAcpxSessionBannerLeavesRealAcpxLinesAlone: the filter only takes
// out the SessionConnectionStatus banner, never any other line acpx writes.
// A prefix match on "[acpx]" alone would eat real diagnostics (e.g. an acpx
// error dump), so the filter keys on the trailing status suffix as well.
func TestStripAcpxSessionBannerLeavesRealAcpxLinesAlone(t *testing.T) {
	in := "[acpx] fatal: something exploded\n" +
		"[acpx] session x (u) · /cwd · agent starting\n" +
		"[acpx] refusing to overwrite existing lock at ...\n"
	got := stripAcpxSessionBanner(in)
	for _, want := range []string{"fatal: something exploded", "refusing to overwrite existing lock"} {
		if !strings.Contains(got, want) {
			t.Errorf("expected %q to survive, got: %q", want, got)
		}
	}
	if strings.Contains(got, "agent starting") {
		t.Errorf("banner survived: %q", got)
	}
}

// TestStderrTailTextStripsBanner: the tail helper is what feeds every
// escalation comment (finishOne -> failNote+stderrTail). If it leaks the
// banner, an operator reads "agent starting" as the failure reason —
// this is the exact confusion issue #815 was opened to end.
func TestStderrTailTextStripsBanner(t *testing.T) {
	runDir := t.TempDir()
	tail := "[acpx] session agentloop-r-issue-807 (b3b30f91) · /data/issues/807 · agent starting\n" +
		"chmod: Operation not permitted\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.StderrFile), []byte(tail), 0o644); err != nil {
		t.Fatal(err)
	}
	got, _ := stderrTailText(runDir)
	if strings.Contains(got, "agent starting") {
		t.Errorf("stderrTailText leaked the acpx session banner: %q", got)
	}
	if !strings.Contains(got, "chmod: Operation not permitted") {
		t.Errorf("stderrTailText dropped the real diagnostic: %q", got)
	}
}

// TestStderrTailBannerOnlyIsEmpty: a stderr tail that carries nothing but
// the cosmetic session banner (the shape of every successful run's stderr,
// and of most acpx-startup failures) must not be surfaced as a fenced code
// block in the escalation — that block would say "here is the reason your
// run died" while quoting a line the same acpx writes when everything is
// fine. Callers rely on stderrTail returning "" so they can append
// unconditionally without producing a misleading section.
func TestStderrTailBannerOnlyIsEmpty(t *testing.T) {
	runDir := t.TempDir()
	tail := "[acpx] session agentloop-r-issue-1 (u) · /cwd · agent starting\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.StderrFile), []byte(tail), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := stderrTail(runDir); got != "" {
		t.Errorf("stderrTail on a banner-only tail = %q, want empty", got)
	}
}
