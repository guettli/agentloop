// Package buildinfo exposes the version, commit and build date of the running
// agentloop binary, plus the process start time used to compute uptime in the
// Web UI footer.
//
// Defaults come from runtime/debug.ReadBuildInfo() so a plain "go build" picks
// up the VCS revision automatically. Release builds can override the values
// with -ldflags "-X github.com/guettli/agentloop/internal/buildinfo.Version=..."
// at link time.
package buildinfo

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"time"
)

// These are set with -ldflags at link time. When empty, Get() falls back to
// runtime/debug.ReadBuildInfo() so non-release builds still report something
// useful.
var (
	Version = ""
	Commit  = ""
	Date    = ""
)

// startTime is the moment the process started. It is captured at package init
// so any caller of Get() observes the same value for the life of the process.
var startTime = time.Now()

// Info is a snapshot of build metadata.
type Info struct {
	// Version is the human-readable release name (e.g. "v0.5.1") or "dev" when
	// the binary was not stamped with -ldflags.
	Version string
	// Commit is the VCS revision. The full SHA is preserved; callers can
	// shorten it for display.
	Commit string
	// CommitShort is the first 12 characters of Commit, for compact UI display.
	CommitShort string
	// Date is the build date as an RFC3339 timestamp string, or empty if
	// unknown.
	Date string
	// GoVersion is the runtime Go version (e.g. "go1.26.3").
	GoVersion string
	// Modified is true when the VCS working tree had uncommitted changes at
	// build time (only meaningful for builds done from a checkout).
	Modified bool
	// StartTime is the moment the process started, used to derive uptime.
	StartTime time.Time
}

// Get returns the current build info. Multiple calls return equivalent values
// for the life of the process.
func Get() Info {
	i := Info{
		Version:   Version,
		Commit:    Commit,
		Date:      Date,
		GoVersion: runtime.Version(),
		StartTime: startTime,
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				if i.Commit == "" {
					i.Commit = s.Value
				}
			case "vcs.time":
				if i.Date == "" {
					i.Date = s.Value
				}
			case "vcs.modified":
				i.Modified = s.Value == "true"
			}
		}
		if i.Version == "" && info.Main.Version != "" && info.Main.Version != "(devel)" {
			i.Version = info.Main.Version
		}
	}
	if i.Version == "" {
		i.Version = "dev"
	}
	if i.Commit != "" {
		const shortLen = 12
		if len(i.Commit) >= shortLen {
			i.CommitShort = i.Commit[:shortLen]
		} else {
			i.CommitShort = i.Commit
		}
		if i.Modified {
			i.CommitShort += "-dirty"
		}
	}
	return i
}

// Uptime returns the duration between now and the process start time. The
// result is rounded to the nearest second so it stays readable in the UI.
func (i Info) Uptime(now time.Time) time.Duration {
	return now.Sub(i.StartTime).Round(time.Second)
}

// String returns a one-line summary suitable for copy-pasting into a bug
// report.
func (i Info) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "agentloop %s", i.Version)
	if i.CommitShort != "" {
		fmt.Fprintf(&b, " (%s)", i.CommitShort)
	}
	if i.Date != "" {
		fmt.Fprintf(&b, " built %s", i.Date)
	}
	fmt.Fprintf(&b, " %s/%s %s", runtime.GOOS, runtime.GOARCH, i.GoVersion)
	return b.String()
}
