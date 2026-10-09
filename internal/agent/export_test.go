package agent

import "time"

// SetShutdownGrace overrides the SIGTERM→SIGKILL grace window for the calling
// test and restores the previous value on t.Cleanup. The Cleanup-only
// interface keeps it impossible to call from production code, which never has
// a *testing.T to hand in.
func SetShutdownGrace(t interface{ Cleanup(func()) }, d time.Duration) {
	prev := shutdownGrace
	shutdownGrace = d
	t.Cleanup(func() { shutdownGrace = prev })
}

// SetEnsureSessionTimeout overrides the session-setup bound for the calling
// test and restores it on Cleanup. Same Cleanup-only seam as SetShutdownGrace.
func SetEnsureSessionTimeout(t interface{ Cleanup(func()) }, d time.Duration) {
	prev := ensureSessionTimeout
	ensureSessionTimeout = d
	t.Cleanup(func() { ensureSessionTimeout = prev })
}

// SetEnsureStuckDiagnosticLead overrides how long before the deadline the
// stuck-process snapshot is taken, for the calling test, restoring it on
// Cleanup. Setting it to 0 disables the watcher.
func SetEnsureStuckDiagnosticLead(t interface{ Cleanup(func()) }, d time.Duration) {
	prev := ensureStuckDiagnosticLead
	ensureStuckDiagnosticLead = d
	t.Cleanup(func() { ensureStuckDiagnosticLead = prev })
}
