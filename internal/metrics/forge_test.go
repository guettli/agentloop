package metrics

import (
	"strings"
	"testing"
)

func TestForgeCountersRender(t *testing.T) {
	r := NewRegistry()
	r.IncForgeReconcile("agentloop", "ok")
	r.IncForgeReconcile("agentloop", "ok")
	r.IncForgeReconcile("agentloop", "error")
	r.IncForgeDirtyMarked("agentloop")
	r.IncForgeResync("agentloop", "startup")
	r.IncForgeResync("agentloop", "periodic")

	// A second loop must not collide with the first — series are keyed by the
	// full label set so {loop="sharedinbox"} sits beside {loop="agentloop"}.
	r.IncForgeReconcile("sharedinbox", "ok")
	r.IncForgeDirtyMarked("sharedinbox")
	r.IncForgeResync("sharedinbox", "startup")

	var b strings.Builder
	if err := r.Render(&b); err != nil {
		t.Fatalf("Render: %v", err)
	}
	out := b.String()
	for _, want := range []string{
		`forgemirror_reconcile_total{loop="agentloop",result="ok"} 2`,
		`forgemirror_reconcile_total{loop="agentloop",result="error"} 1`,
		`forgemirror_reconcile_total{loop="sharedinbox",result="ok"} 1`,
		`forgemirror_dirty_marked_total{loop="agentloop"} 1`,
		`forgemirror_dirty_marked_total{loop="sharedinbox"} 1`,
		`forgemirror_resync_total{loop="agentloop",trigger="startup"} 1`,
		`forgemirror_resync_total{loop="agentloop",trigger="periodic"} 1`,
		`forgemirror_resync_total{loop="sharedinbox",trigger="startup"} 1`,
		"# TYPE forgemirror_reconcile_total counter",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered output missing %q\n---\n%s", want, out)
		}
	}
}

func TestForgeCountersNilSafe(t *testing.T) {
	var r *Registry
	// Must not panic on a nil registry (the adapter wraps a possibly-nil reg).
	r.IncForgeReconcile("agentloop", "ok")
	r.IncForgeDirtyMarked("agentloop")
	r.IncForgeResync("agentloop", "startup")
	r.IncForgeReconcileStuck("agentloop")
	r.IncWebhookReceived("agentloop", "issues")
	r.IncWebhookRejected("bad_signature")
}

func TestWebhookCountersRender(t *testing.T) {
	r := NewRegistry()
	r.IncWebhookReceived("agentloop", "issues")
	r.IncWebhookReceived("agentloop", "issues")
	r.IncWebhookReceived("agentloop", "issue_comment")
	r.IncWebhookReceived("sharedinbox", "pull_request")
	r.IncWebhookRejected("bad_signature")
	r.IncWebhookRejected("unknown_loop")
	r.IncForgeReconcileStuck("agentloop")

	var b strings.Builder
	if err := r.Render(&b); err != nil {
		t.Fatalf("Render: %v", err)
	}
	out := b.String()
	for _, want := range []string{
		`agentloop_webhook_received_total{loop="agentloop",event="issues"} 2`,
		`agentloop_webhook_received_total{loop="agentloop",event="issue_comment"} 1`,
		`agentloop_webhook_received_total{loop="sharedinbox",event="pull_request"} 1`,
		`agentloop_webhook_rejected_total{reason="bad_signature"} 1`,
		`agentloop_webhook_rejected_total{reason="unknown_loop"} 1`,
		"# TYPE agentloop_webhook_received_total counter",
		"# TYPE agentloop_webhook_rejected_total counter",
		`forgemirror_reconcile_stuck_total{loop="agentloop"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered output missing %q\n---\n%s", want, out)
		}
	}
}
