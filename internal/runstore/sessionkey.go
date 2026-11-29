package runstore

import (
	"path/filepath"
	"strings"
)

// SessionSnapshotKeyDir derives the RunStore key for an environment snapshot
// from the run dir and the acpx session name. It replaces the per-run
// "run-<ts>" basename with a stable "run-sess-<session>" sibling so save and
// restore agree across runs (a resumed run keys the same snapshot the killed
// run wrote); the "run-" prefix keeps it parseable as a RunRef. The leader
// finds the snapshot at SessionSnapshotKeyDir(<metaDir>/run-x, session)/
// SessionSnapshotFile.
func SessionSnapshotKeyDir(runDir, session string) string {
	return filepath.Join(filepath.Dir(runDir), "run-"+SessionSnapshotRunTS(session))
}

// SessionSnapshotRunTS is the RunRef.RunTS under which session's environment
// snapshot is stored (the RunTS of SessionSnapshotKeyDir).
func SessionSnapshotRunTS(session string) string {
	return "sess-" + sanitizePathSegment(session)
}

// sanitizePathSegment maps a session name to a safe single path segment. Session
// names are already [a-z0-9-]; this only guards against an unexpected character
// reaching a filesystem path.
func sanitizePathSegment(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	if b.Len() == 0 {
		return "session"
	}
	return b.String()
}
