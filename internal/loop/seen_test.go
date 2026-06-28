package loop

import (
	"context"
	"strings"
	"testing"
)

// TestRenderSeenSection asserts the rendered note carries the shared
// "Current state:" prefix used by the wait-state block (#537), so a reader
// sees the same label whether the tick has classified the wait or not.
func TestRenderSeenSection(t *testing.T) {
	got := renderSeenSection()
	if !strings.HasPrefix(got, "**Current state:**") {
		t.Errorf("expected the Current state prefix, got %q", got)
	}
	if !strings.Contains(got, "received") {
		t.Errorf("expected the received acknowledgement wording, got %q", got)
	}
}

// TestApplySeenSectionPrependsAtTop guards the prepend contract: the block
// is inserted at the top of the body, above the user's description.
func TestApplySeenSectionPrependsAtTop(t *testing.T) {
	const open = "<!-- agentloop:seen -->"
	const close = "<!-- /agentloop:seen -->"
	body := "Original description.\n"
	got := applySeenSection(body)
	if !strings.Contains(got, open) || !strings.Contains(got, close) {
		t.Errorf("missing marker tags: %q", got)
	}
	if !strings.HasPrefix(got, open) {
		t.Errorf("seen block must sit at the top of the body, got %q", got)
	}
	if !strings.Contains(got, "Original description.") {
		t.Errorf("original body should be preserved, got %q", got)
	}
}

// TestApplySeenSectionIdempotent: a second application against an already-
// upserted body is byte-identical.
func TestApplySeenSectionIdempotent(t *testing.T) {
	body := "Feature foo.\n"
	first := applySeenSection(body)
	second := applySeenSection(first)
	if first != second {
		t.Errorf("re-applying must be byte-identical\nfirst:\n%q\nsecond:\n%q", first, second)
	}
}

// TestApplySeenSectionDoesNotOverwriteWaitState: once the agentloop:waitstate
// block has been written by the tick (the richer "Current state:" note from
// #537), applySeenSection must leave the body unchanged so the issue does
// not regress back to the bare "received" wording.
func TestApplySeenSectionDoesNotOverwriteWaitState(t *testing.T) {
	body := "<!-- agentloop:waitstate -->\n**Current state:** 💤 waiting for agent\n<!-- /agentloop:waitstate -->\n\nFeature.\n"
	got := applySeenSection(body)
	if got != body {
		t.Errorf("applySeenSection must be a no-op when waitstate is present\nbefore:\n%q\nafter:\n%q", body, got)
	}
}

// TestApplyWaitStateNoteStripsSeenBlock: the eviction contract — when the
// tick upserts the wait-state note, the lighter agentloop:seen
// acknowledgement is stripped in the same write so the body does not carry
// two "Current state:" lines side by side.
func TestApplyWaitStateNoteStripsSeenBlock(t *testing.T) {
	body := "<!-- agentloop:seen -->\n" + renderSeenSection() + "\n<!-- /agentloop:seen -->\n\nFeature.\n"
	got := applyWaitStateNote(body, waitStateSegments(WaitForAgent), false)
	if strings.Contains(got, "<!-- agentloop:seen -->") {
		t.Errorf("seen block should have been stripped when waitstate was upserted, got:\n%q", got)
	}
	if !strings.Contains(got, "<!-- agentloop:waitstate -->") {
		t.Errorf("waitstate block should have been written, got:\n%q", got)
	}
	if !strings.Contains(got, "Feature.") {
		t.Errorf("original body should survive, got:\n%q", got)
	}
}

// TestSyncSeenSectionWritesOnce: a freshly-created issue gets the
// agentloop:seen block written on first sync; a second sync against the
// same body makes no further UpdateIssueBody call.
func TestSyncSeenSectionWritesOnce(t *testing.T) {
	f := newFake()
	f.add(7, "guettli", "open")
	f.issues[7].Body = "Original description.\n"

	r := newRunner(t, f, stub(t, "true"))

	if err := r.syncSeenSection(context.Background(), 7); err != nil {
		t.Fatalf("syncSeenSection: %v", err)
	}
	body := f.issues[7].Body
	if !strings.Contains(body, "<!-- agentloop:seen -->") {
		t.Fatalf("seen block missing from body:\n%s", body)
	}
	if !strings.Contains(body, "Original description.") {
		t.Errorf("original body should be preserved, got:\n%s", body)
	}
	if got := f.bodyUpdates[7]; got != 1 {
		t.Fatalf("expected 1 UpdateIssueBody call after first sync, got %d", got)
	}

	// Re-deliveries of the same issues/opened payload must not re-write the
	// body: the block is byte-identical the second time around.
	if err := r.syncSeenSection(context.Background(), 7); err != nil {
		t.Fatalf("syncSeenSection (redelivery): %v", err)
	}
	if got := f.bodyUpdates[7]; got != 1 {
		t.Errorf("redelivery must not call UpdateIssueBody again, got %d total", got)
	}
}

// TestSyncSeenSectionSkipsWhenWaitStatePresent: an issue that already
// carries the richer wait-state note is left untouched — the bare
// "received" wording must not regress a body that has already been
// classified.
func TestSyncSeenSectionSkipsWhenWaitStatePresent(t *testing.T) {
	f := newFake()
	f.add(11, "guettli", "open")
	f.issues[11].Body = "<!-- agentloop:waitstate -->\n**Current state:** 💤 waiting for agent\n<!-- /agentloop:waitstate -->\n\nDescription.\n"

	r := newRunner(t, f, stub(t, "true"))
	before := f.bodyUpdates[11]

	if err := r.syncSeenSection(context.Background(), 11); err != nil {
		t.Fatalf("syncSeenSection: %v", err)
	}
	if got := f.bodyUpdates[11]; got != before {
		t.Errorf("UpdateIssueBody should not have been called, before=%d after=%d", before, got)
	}
	if strings.Contains(f.issues[11].Body, "<!-- agentloop:seen -->") {
		t.Errorf("seen block must not have been written alongside waitstate, got:\n%s", f.issues[11].Body)
	}
}

// TestAcknowledgeOpenedIssuesHonorsHintSet: only the issue numbers passed
// via OpenedIssues are acknowledged; other open issues are left alone.
// Guards the contract that the fast-ack path is driven solely by the
// webhook layer's "freshly opened" hints, not by a body scan.
func TestAcknowledgeOpenedIssuesHonorsHintSet(t *testing.T) {
	f := newFake()
	f.add(20, "guettli", "open")
	f.add(21, "guettli", "open")
	f.issues[20].Body = "Twenty.\n"
	f.issues[21].Body = "Twenty-one.\n"

	r := newRunner(t, f, stub(t, "true"))
	r.OpenedIssues = map[int]bool{20: true}

	if err := r.acknowledgeOpenedIssues(context.Background()); err != nil {
		t.Fatalf("acknowledgeOpenedIssues: %v", err)
	}
	if !strings.Contains(f.issues[20].Body, "<!-- agentloop:seen -->") {
		t.Errorf("issue 20 should have been acknowledged, got:\n%s", f.issues[20].Body)
	}
	if strings.Contains(f.issues[21].Body, "<!-- agentloop:seen -->") {
		t.Errorf("issue 21 should NOT have been acknowledged (not in hint set), got:\n%s", f.issues[21].Body)
	}
}

// TestAcknowledgeOpenedIssuesNoHintsIsNoOp: an empty hint set short-
// circuits without any forge calls.
func TestAcknowledgeOpenedIssuesNoHintsIsNoOp(t *testing.T) {
	f := newFake()
	f.add(30, "guettli", "open")

	r := newRunner(t, f, stub(t, "true"))
	r.OpenedIssues = nil

	if err := r.acknowledgeOpenedIssues(context.Background()); err != nil {
		t.Fatalf("acknowledgeOpenedIssues: %v", err)
	}
	if got := f.bodyUpdates[30]; got != 0 {
		t.Errorf("no hints should produce no UpdateIssueBody calls, got %d", got)
	}
}
