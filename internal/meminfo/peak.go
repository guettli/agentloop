// Package meminfo reads the peak resident memory of the running
// container/process. The worker logs this on exit so an OOM kill — or a
// near-miss that cAdvisor's ~60s sampling never caught — is explainable after
// the fact, and so worker memory limits can be sized from real peaks instead
// of undersampled cAdvisor snapshots (issue #1175).
package meminfo

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Peak source tags returned by PeakRSSBytes. They name where the number came
// from so a reader can tell a whole-container peak (includes the acpx child +
// tools, the thing that actually OOMs) from the process-only getrusage
// fallback that undercounts children.
const (
	SourceCgroupV2 = "cgroup.memory.peak"
	SourceCgroupV1 = "cgroup.memory.max_usage_in_bytes"
	SourceRUMaxRSS = "ru_maxrss"
)

// cgroup peak-usage files, held as vars so tests can point them at temp files
// emulating the cgroup v2 / v1 layouts.
var (
	cgroupV2PeakPath = "/sys/fs/cgroup/memory.peak"
	cgroupV1PeakPath = "/sys/fs/cgroup/memory/memory.max_usage_in_bytes"
)

// PeakRSSBytes returns the peak resident memory in bytes and a short source
// tag. It prefers the cgroup v2 whole-container peak (memory.peak), falls back
// to the cgroup v1 equivalent (memory.max_usage_in_bytes), and finally to
// getrusage(RUSAGE_SELF).Maxrss — which is process-only and therefore
// undercounts the acpx child, so it is tagged SourceRUMaxRSS to signal that.
func PeakRSSBytes() (int64, string, error) {
	if v, err := readCgroupPeak(cgroupV2PeakPath); err == nil {
		return v, SourceCgroupV2, nil
	}
	if v, err := readCgroupPeak(cgroupV1PeakPath); err == nil {
		return v, SourceCgroupV1, nil
	}
	var ru unix.Rusage
	if err := unix.Getrusage(unix.RUSAGE_SELF, &ru); err != nil {
		return 0, "", fmt.Errorf("getrusage: %w", err)
	}
	// On Linux ru_maxrss is reported in KiB (and is already int64).
	return ru.Maxrss * 1024, SourceRUMaxRSS, nil
}

// readCgroupPeak parses a single-integer cgroup memory file (bytes).
func readCgroupPeak(path string) (int64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	v, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse %s: %w", path, err)
	}
	return v, nil
}

// FormatMiB renders a byte count as a whole-mebibyte string ("3814Mi"),
// matching the memory units operators set on the worker Job's resource limits.
func FormatMiB(b int64) string {
	return fmt.Sprintf("%dMi", b/(1024*1024))
}
