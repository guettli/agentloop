package forgemirror

// Metrics is the small, nil-tolerant observability surface the mirror and
// Reconciler emit to. It is an interface so forgemirror does not depend on
// internal/metrics; the daemon passes a Registry-backed adapter. All methods
// must be safe for concurrent use and non-blocking.
type Metrics interface {
	// ReconcileResult records one Reconciler GET outcome: "ok" or "error".
	ReconcileResult(result string)
	// DirtyMarked records one resource marked dirty.
	DirtyMarked()
	// Resynced records one ResyncLists run by trigger: "startup" or "periodic".
	Resynced(trigger string)
}

// AttachMetrics sets the mirror's metrics sink. Pass nil to disable. Not safe
// to call concurrently with active use; call it right after Open.
func (m *Mirror) AttachMetrics(mm Metrics) { m.metrics = mm }

func (m *Mirror) recordDirtyMarked() {
	if m.metrics != nil {
		m.metrics.DirtyMarked()
	}
}

func (m *Mirror) recordReconcile(result string) {
	if m.metrics != nil {
		m.metrics.ReconcileResult(result)
	}
}
