package metrics

import "testing"

func TestForgeCountersExposed(t *testing.T) {
	r := NewRegistry()
	r.IncForgeReconcile("agentloop", "ok")
	r.IncForgeReconcile("agentloop", "ok")
	r.IncForgeReconcile("agentloop", "error")
	r.IncForgeReconcileStuck("agentloop")
	r.IncForgeDirtyMarked("agentloop")
	r.IncForgeResync("agentloop", "startup")
	r.IncForgeResync("agentloop", "periodic")

	// A second loop must not collide with the first — the attribute set is part
	// of the series identity, so {loop="sharedinbox"} sits beside it.
	r.IncForgeReconcile("sharedinbox", "ok")
	r.IncForgeDirtyMarked("sharedinbox")

	mustContain(t, scrape(t, r),
		"# TYPE forgemirror_reconcile_total counter",
		`forgemirror_reconcile_total{loop="agentloop",result="ok"} 2`,
		`forgemirror_reconcile_total{loop="agentloop",result="error"} 1`,
		`forgemirror_reconcile_total{loop="sharedinbox",result="ok"} 1`,
		`forgemirror_reconcile_stuck_total{loop="agentloop"} 1`,
		`forgemirror_dirty_marked_total{loop="agentloop"} 1`,
		`forgemirror_dirty_marked_total{loop="sharedinbox"} 1`,
		`forgemirror_resync_total{loop="agentloop",trigger="startup"} 1`,
		`forgemirror_resync_total{loop="agentloop",trigger="periodic"} 1`,
	)
}

func TestWebhookCountersExposed(t *testing.T) {
	r := NewRegistry()
	r.IncWebhookReceived("agentloop", "issues")
	r.IncWebhookReceived("agentloop", "issues")
	r.IncWebhookReceived("agentloop", "issue_comment")
	r.IncWebhookReceived("sharedinbox", "pull_request")
	r.IncWebhookRejected("bad_signature")
	r.IncWebhookRejected("unknown_loop")

	mustContain(t, scrape(t, r),
		"# TYPE agentloop_webhook_received_total counter",
		"# TYPE agentloop_webhook_rejected_total counter",
		`agentloop_webhook_received_total{event="issues",loop="agentloop"} 2`,
		`agentloop_webhook_received_total{event="issue_comment",loop="agentloop"} 1`,
		`agentloop_webhook_received_total{event="pull_request",loop="sharedinbox"} 1`,
		`agentloop_webhook_rejected_total{reason="bad_signature"} 1`,
		`agentloop_webhook_rejected_total{reason="unknown_loop"} 1`,
	)
}
