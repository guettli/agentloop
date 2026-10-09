package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ensureStuckDiagnosticLead is how long before the session-setup deadline the
// watcher snapshots the acpx process tree. It must be comfortably larger than
// the time a snapshot takes and smaller than ensureSessionTimeout, so the
// snapshot happens while acpx is still alive and BEFORE setGracefulCancel's
// SIGTERM starts tearing it down.
//
// A var, not a const, for the same test-seam reason as ensureSessionTimeout and
// shutdownGrace: a test sets it to 0 to disable the watcher, or small to drive
// it quickly.
var ensureStuckDiagnosticLead = 15 * time.Second

// stuckDiagnosticHeader marks the section captureStuckDiagnostic produces, so a
// reader scanning a hung run's stderr can find it, mirroring
// startupDiagnosticHeader.
const stuckDiagnosticHeader = "--- agentloop session-setup stuck diagnostic ---"

// maxProcTreeNodes caps the BFS so a pathological /proc (a fork bomb, or a pid
// reused as its own ancestor) cannot make the snapshot run unbounded.
const maxProcTreeNodes = 128

// captureStuckDiagnostic snapshots the process tree rooted at rootPid and the
// container's TCP connection table, as plain text to append to a hung run's
// stderr.
//
// It exists because `acpx sessions ensure` on the claude path hangs for the
// whole session-setup timeout and is then killed having written NOTHING — so
// the output the caller would otherwise persist is empty, and the one question
// that matters ("blocked on what?") has no recorded answer. A read of /proc for
// the still-live tree, taken a few seconds before the kill, is the only place
// that answer exists; once the process is reaped the /proc entries are gone.
//
// Everything here is best-effort and read-only. A /proc file that vanished
// between listing and reading, or a kernel that does not expose a field, is
// skipped rather than failing the snapshot. All reads are same-uid — acpx runs
// as this worker's own uid, so its wchan/stat are readable — and /proc/net/tcp*
// is world-readable. An empty result means nothing could be read; the caller
// falls back to whatever output it had.
func captureStuckDiagnostic(rootPid int, home string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "acpx sessions ensure did not finish within %s; snapshot of the live process tree\n", ensureSessionTimeout)
	fmt.Fprintf(&b, "taken %s before the kill, so an operator can see what session setup was blocked on.\n", ensureStuckDiagnosticLead)
	fmt.Fprintf(&b, "worker uid=%d gid=%d  root pid=%d\n\n", os.Getuid(), os.Getgid(), rootPid)

	tree := procTree(rootPid)
	if len(tree) == 0 {
		// The root already exited (so this was not the hang we meant to catch)
		// or /proc is unreadable. Either way there is nothing to say.
		fmt.Fprintf(&b, "process tree: pid %d not found in /proc (already exited, or /proc unreadable)\n", rootPid)
	} else {
		fmt.Fprintf(&b, "process tree (pid / state / wchan / comm):\n")
		for _, pid := range tree {
			comm, state, _, ok := readProcStat(pid)
			if !ok {
				fmt.Fprintf(&b, "  %-7d (vanished)\n", pid)
				continue
			}
			wchan := readWchan(pid)
			fmt.Fprintf(&b, "  %-7d %-3s %-24s %s\n", pid, state, wchan, comm)
		}
		fmt.Fprintf(&b, "\n  state R = running, S = sleeping (interruptible), D = uninterruptible;\n")
		fmt.Fprintf(&b, "  wchan is the kernel function the task is parked in (0 = on-CPU). A socket\n")
		fmt.Fprintf(&b, "  wait + a SYN_SENT/ESTABLISHED connection below means it is waiting on the\n")
		fmt.Fprintf(&b, "  network; a futex/pipe wait with no connection means it is waiting on\n")
		fmt.Fprintf(&b, "  something local.\n")
	}

	if conns := tcpConnections(); conns != "" {
		fmt.Fprintf(&b, "\nopen TCP connections (non-listening), state local -> remote:\n%s", conns)
	} else {
		fmt.Fprintf(&b, "\nopen TCP connections (non-listening): none\n")
	}

	if tail := acpxLogTail(home); tail != "" {
		fmt.Fprintf(&b, "\n%s", tail)
	}

	return b.String()
}

// procTree returns rootPid and its descendants, breadth-first, capped at
// maxProcTreeNodes. It reads every /proc/<pid>/stat once to learn parentage,
// which is cheap next to a 5-minute hang. A pid whose stat cannot be read is
// omitted from the parentage map, so an unreadable child simply does not appear.
func procTree(rootPid int) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	children := map[int][]int{}
	exists := map[int]bool{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue // not a pid dir
		}
		exists[pid] = true
		if _, _, ppid, ok := readProcStat(pid); ok {
			children[ppid] = append(children[ppid], pid)
		}
	}
	if !exists[rootPid] {
		return nil
	}
	var out []int
	seen := map[int]bool{}
	queue := []int{rootPid}
	for len(queue) > 0 && len(out) < maxProcTreeNodes {
		pid := queue[0]
		queue = queue[1:]
		if seen[pid] {
			continue // guard against a reused-pid cycle
		}
		seen[pid] = true
		out = append(out, pid)
		kids := append([]int(nil), children[pid]...)
		sort.Ints(kids)
		queue = append(queue, kids...)
	}
	return out
}

// readProcStat returns the comm, single-letter state and parent pid from
// /proc/<pid>/stat. comm is delimited by the first '(' and the LAST ')', because
// a process can name itself "(x) y)" — the fields after it are only
// unambiguous once that whole span is removed.
func readProcStat(pid int) (comm, state string, ppid int, ok bool) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", "", 0, false
	}
	s := string(b)
	open := strings.IndexByte(s, '(')
	closeIdx := strings.LastIndexByte(s, ')')
	if open < 0 || closeIdx < 0 || closeIdx < open {
		return "", "", 0, false
	}
	comm = s[open+1 : closeIdx]
	rest := strings.Fields(s[closeIdx+1:])
	if len(rest) < 2 {
		return "", "", 0, false
	}
	state = rest[0]
	ppid, _ = strconv.Atoi(rest[1])
	return comm, state, ppid, true
}

// readWchan returns the symbolic kernel wait channel of pid, or "0" when the
// task is on-CPU, or "?" when the field is unreadable (older kernels, or the
// task exited). The kernel already renders this symbolically for a same-uid
// reader, so no symbol table is needed here.
func readWchan(pid int) string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/wchan", pid))
	if err != nil {
		return "?"
	}
	w := strings.TrimSpace(string(b))
	if w == "" {
		return "?"
	}
	return w
}

// tcpConnections returns the container's non-listening TCP connections as
// "STATE local -> remote" lines, IPv4 and IPv6. In a Kubernetes Pod the network
// namespace holds only this run's processes, so every connection here belongs
// to the acpx tree — no socket-inode-to-pid mapping is needed to attribute them.
func tcpConnections() string {
	var b strings.Builder
	for _, path := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		lines := strings.Split(string(data), "\n")
		for i, line := range lines {
			if i == 0 {
				continue // header
			}
			f := strings.Fields(line)
			if len(f) < 4 {
				continue
			}
			st := f[3]
			if st == "0A" { // LISTEN — not what a hang waits on
				continue
			}
			local := decodeHexAddr(f[1])
			remote := decodeHexAddr(f[2])
			fmt.Fprintf(&b, "  %-12s %-24s -> %s\n", tcpStateName(st), local, remote)
		}
	}
	return b.String()
}

// decodeHexAddr turns a /proc/net/tcp hex "ADDR:PORT" field into a readable
// address. IPv4 addresses are stored as a little-endian 32-bit word; IPv6 as
// four little-endian words. A field it does not recognise is returned verbatim,
// so an unexpected format degrades to raw hex rather than a wrong address.
func decodeHexAddr(field string) string {
	i := strings.IndexByte(field, ':')
	if i < 0 {
		return field
	}
	hexAddr, hexPort := field[:i], field[i+1:]
	port, err := strconv.ParseInt(hexPort, 16, 32)
	if err != nil {
		return field
	}
	switch len(hexAddr) {
	case 8: // IPv4, little-endian
		var octets [4]int64
		okAll := true
		for j := range 4 {
			v, err := strconv.ParseInt(hexAddr[j*2:j*2+2], 16, 32)
			if err != nil {
				okAll = false
				break
			}
			octets[3-j] = v // little-endian: last hex byte is the first octet
		}
		if okAll {
			return fmt.Sprintf("%d.%d.%d.%d:%d", octets[0], octets[1], octets[2], octets[3], port)
		}
	case 32: // IPv6 — print the words grouped; exact form is secondary to "there is a v6 remote"
		var groups []string
		for j := 0; j+4 <= 32; j += 4 {
			groups = append(groups, hexAddr[j:j+4])
		}
		return fmt.Sprintf("[%s]:%d", strings.Join(groups, ":"), port)
	}
	return fmt.Sprintf("%s:%d", hexAddr, port)
}

// tcpStateName maps the /proc/net/tcp hex state to its name. The ones that
// matter for a stuck connect/handshake are SYN_SENT (connect never completed)
// and ESTABLISHED (connected, so the wait is on a reply, not the link).
func tcpStateName(hex string) string {
	switch hex {
	case "01":
		return "ESTABLISHED"
	case "02":
		return "SYN_SENT"
	case "03":
		return "SYN_RECV"
	case "04":
		return "FIN_WAIT1"
	case "05":
		return "FIN_WAIT2"
	case "06":
		return "TIME_WAIT"
	case "07":
		return "CLOSE"
	case "08":
		return "CLOSE_WAIT"
	case "09":
		return "LAST_ACK"
	case "0A":
		return "LISTEN"
	case "0B":
		return "CLOSING"
	default:
		return "ST_" + hex
	}
}

// acpxLogTail returns the tail of the most recently modified acpx log under
// $HOME/.acpx, so a hang that acpx DID narrate to its own log (but not to
// stdout) still leaves a trace on the run's stderr page. Best-effort: no acpx
// dir, no log files, or an unreadable file yields "".
func acpxLogTail(home string) string {
	if home == "" {
		return ""
	}
	root := filepath.Join(home, ".acpx")
	var newest string
	var newestMod time.Time
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".log") && !strings.HasSuffix(name, ".jsonl") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.ModTime().After(newestMod) {
			newestMod = info.ModTime()
			newest = path
		}
		return nil
	})
	if newest == "" {
		return ""
	}
	data, err := os.ReadFile(newest)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	const tailN = 40
	if len(lines) > tailN {
		lines = lines[len(lines)-tailN:]
	}
	return fmt.Sprintf("tail of newest acpx log %s (mod %s):\n  %s\n",
		newest, newestMod.UTC().Format(time.RFC3339), strings.Join(lines, "\n  "))
}
