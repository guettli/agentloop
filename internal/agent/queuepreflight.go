package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// The acpx queue owner is the process that actually talks to the agent, and
// acpx starts it like this:
//
//	spawn(process.execPath, args, {detached: true, stdio: "ignore", ...}).unref()
//
// It then polls 120 × 50ms for the owner to bind its socket and, if it never
// does, throws "Session queue owner failed to start" — a timeout, with no exit
// code and no output, because nothing was ever watching the child. When the
// owner dies on its first syscall, that message is all anyone ever sees.
//
// That is how the 2026-07-12/13 outage stayed unexplained for hours: acpx's
// ensureQueueDir() does
//
//	await fs.mkdir(baseDir, {recursive: true, mode: 0o700});
//	await fs.chmod(baseDir, 0o700);
//
// and the queue dir was a root-owned Kubernetes emptyDir, so chmod returned
// EPERM to a uid-1000 worker. Every run died at startup and said nothing about
// why (issue #815, fixed in #814).
//
// We cannot make acpx watch its own child. What we can do is refuse to hand it
// a directory it cannot use, and say exactly what is wrong — so the next
// instance of this class is a one-line error instead of a day of archaeology.

// preflightQueueDir checks that acpx will be able to prepare its queue
// directory, by doing to it precisely what acpx does: create it, then chmod it
// to 0700. It returns a diagnosis naming the directory, its owner, its mode and
// the uid we run as — everything acpx's own error omits.
//
// A nil error means acpx's ensureQueueDir() will succeed on this directory.
func preflightQueueDir(home string) error {
	if home == "" {
		// No HOME: acpx falls back to the process's own home. Nothing we can
		// usefully check, and nothing that has ever broken this way.
		return nil
	}
	dir := filepath.Join(home, ".acpx", "queues")

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("acpx queue dir %s cannot be created (%w); acpx would fail with "+
			"%q and no further detail%s", dir, err, queueOwnerStartupError, describeDir(filepath.Dir(dir)))
	}
	// The chmod is the step that actually failed in #815: a directory can be
	// writable by us (group/other bits) and still refuse our chmod, because
	// chmod is the owner's privilege alone. Writing a probe file would NOT have
	// caught it — only doing what acpx does does.
	if err := queueChmod(dir, 0o700); err != nil {
		return fmt.Errorf("acpx queue dir %s cannot be chmod'ed by this process (%w); acpx chmods it to 0700 "+
			"on every start, so it would fail with %q and no further detail%s",
			dir, err, queueOwnerStartupError, describeDir(dir))
	}
	return nil
}

// queueOwnerStartupError is the message acpx throws when its queue owner never
// comes up — the message that tells you nothing.
const queueOwnerStartupError = "Session queue owner failed to start"

// queueChmod is os.Chmod, as a seam. The failure being guarded here needs a
// directory this process can write to but does not own, and an unprivileged
// test cannot create one: everything it makes, it owns. Overriding this is the
// only honest way to exercise the branch that took the fleet down.
var queueChmod = os.Chmod

// describeDir renders the ownership facts that decide whether a chmod is
// allowed: who owns the directory, what its mode is, and who we are. Returns ""
// when the directory cannot be stat'ed, so the caller's message degrades to the
// underlying error rather than to a lie.
func describeDir(dir string) string {
	fi, err := os.Stat(dir)
	if err != nil {
		return ""
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return fmt.Sprintf(". %s is owned by uid %d gid %d with mode %04o; this process runs as uid %d gid %d "+
		"(chmod is permitted to the owner or root only)",
		dir, st.Uid, st.Gid, fi.Mode().Perm(), os.Getuid(), os.Getgid())
}
