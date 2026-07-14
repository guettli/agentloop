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
