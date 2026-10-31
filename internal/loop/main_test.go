package loop

import (
	"os"
	"testing"
)

// TestMain keeps every test in this package off the network. Several tests set
// a real-looking RepoURL, and Runner.Run's devcontainer lane clones it into the
// clone cache: TestRateLimitsReporterReceivesPrimary used to run a full ~4
// minute `git clone` of github.com/guettli/agentloop, outlive its own 90 s
// rate-limit window and fail (issue #1479). With only the file protocol
// allowed, an accidental network clone fails at once — the lanes treat a clone
// failure as transient and skip — while tests that clone a local fixture repo
// keep working.
func TestMain(m *testing.M) {
	if err := os.Setenv("GIT_ALLOW_PROTOCOL", "file"); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}
