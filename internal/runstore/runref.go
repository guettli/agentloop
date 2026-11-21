package runstore

import (
	"fmt"
	"hash/fnv"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// RunRef identifies a single run on the wire. Its keyspace mirrors the leader's
// run directory — <loop>/issues/<N>.meta/run-<ts> — so the gRPC server can map a
// RunRef back onto the leader's PVC and key commits by it. The per-issue run
// artifacts live under the issue's ".meta" sibling of the clone (metaDir), not
// under the clone directory itself, so the issue path segment carries a ".meta"
// suffix; Issue holds the bare number.
type RunRef struct {
	// Loop is the loop (repository slug) the run belongs to.
	Loop string
	// Issue is the issue number.
	Issue int
	// RunTS is the run timestamp component, i.e. the run directory basename
	// without the "run-" prefix (e.g. "20260820T203915.647177841Z").
	RunTS string
}

// metaSuffix is the directory-name suffix the loop appends to an issue's run
// artifacts directory (metaDir = <issues>/<N>.meta), distinguishing it from the
// clone at <issues>/<N>.
const metaSuffix = ".meta"

// ReservedChatKeyBase is the lowest synthetic issue number the repo-scoped chat
// lane (internal/loop, issue #1040) dispatches a run under. Real forge issue
// numbers are always far below it, so a RunRef whose Issue is >= this value is a
// repo-chat run and is keyed under ChatRunsDirName instead of issues/. That
// keeps the synthetic key clear of the per-issue directory enumerators in
// internal/loop (resumeParkedChats, listLiveLocks, the orphan-meta sweep) that
// scan issues/ and would otherwise treat it as a real, since-closed issue.
// internal/loop.repoChatKeyBase references this so the two never drift.
const ReservedChatKeyBase = 2_000_000_000

// ChatRunsDirName is the keyspace segment for repo-chat runs — a sibling of the
// issues segment. A chat run directory is <loop>/chat-runs/<key>.meta/run-<ts>.
const ChatRunsDirName = "chat-runs"

// chatRunKeySpan bounds the synthetic key's offset above ReservedChatKeyBase so
// the derived issue number stays well inside int range while giving the hash a
// hundred-million-value spread — ample for a per-loop, human-scale set of chats.
const chatRunKeySpan = 100_000_000

// ChatRunKey derives the stable, positive synthetic issue number a repo-chat's
// runs are keyed under (see ReservedChatKeyBase and ChatRunsDirName). The loop
// lane (internal/loop.repoChatKey) dispatches under it and the web UI resolves a
// chat's live run dir with it, so the derivation lives here — the one place both
// sides import — rather than being copied into each and silently drifting.
func ChatRunKey(chatID string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(chatID))
	return ReservedChatKeyBase + int(h.Sum32()%chatRunKeySpan)
}

// keyspaceDir is the path segment a run's Issue keys under: issues/ for a real
// forge issue, ChatRunsDirName for a synthetic repo-chat key.
func keyspaceDir(issue int) string {
	if issue >= ReservedChatKeyBase {
		return ChatRunsDirName
	}
	return "issues"
}

// Validate rejects a RunRef whose fields could make Path name a directory
// other than this run's own. Path joins Loop and RunTS into the path, and
// path.Join cleans "..", so without this a RunTS such as
// "x/../../8.meta/run-y" reaches issue 8's run while Loop and Issue still name
// the caller's own (found in review of #1540 step 1), and enough ".." leaves
// the data directory entirely. Loop and RunTS must therefore each be one plain
// path segment: real loop names, run timestamps and "sess-<session>" keys
// (SessionSnapshotKeyDir) only use letters, digits, '.', '_' and '-'.
func (r RunRef) Validate() error {
	if !plainSegment(r.Loop) {
		return fmt.Errorf("runstore: invalid loop %q", r.Loop)
	}
	if r.Issue <= 0 {
		return fmt.Errorf("runstore: invalid issue %d", r.Issue)
	}
	if !plainSegment(r.RunTS) {
		return fmt.Errorf("runstore: invalid run timestamp %q", r.RunTS)
	}
	return nil
}

// plainSegment reports whether s is a non-empty path segment of letters,
// digits, '.', '_' and '-' that is not "." or "..".
func plainSegment(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// Path returns the RunRef's relative run-directory path, using forward slashes:
// <loop>/issues/<N>.meta/run-<ts> for a real issue, or
// <loop>/chat-runs/<N>.meta/run-<ts> for a synthetic repo-chat key (issue
// #1040). The gRPC server joins it onto its PVC base to recover the on-disk run
// directory.
func (r RunRef) Path() string {
	return path.Join(r.Loop, keyspaceDir(r.Issue), strconv.Itoa(r.Issue)+metaSuffix, "run-"+r.RunTS)
}

// ParseRunDir recovers a RunRef from an absolute run directory by reading its
// trailing <loop>/issues/<N>.meta/run-<ts> components, so it works regardless of
// the PVC mount prefix. The gRPC client uses it to turn the runDir the RunStore
// interface is called with into a RunRef for the wire.
func ParseRunDir(runDir string) (RunRef, error) {
	parts := strings.Split(filepath.ToSlash(filepath.Clean(runDir)), "/")
	// Find the keyspace segment ("issues" or chat-runs) from the right; loop
	// precedes it, the issue/key number and run-<ts> directory follow.
	for i := len(parts) - 1; i >= 1; i-- {
		if parts[i] != "issues" && parts[i] != ChatRunsDirName {
			continue
		}
		if i+2 >= len(parts) {
			break
		}
		loop := parts[i-1]
		issueSeg, ok := strings.CutSuffix(parts[i+1], metaSuffix)
		if !ok {
			return RunRef{}, fmt.Errorf("runstore: run dir %q: issue segment %q missing %q suffix", runDir, parts[i+1], metaSuffix)
		}
		issue, err := strconv.Atoi(issueSeg)
		if err != nil {
			return RunRef{}, fmt.Errorf("runstore: run dir %q: issue segment %q not a number: %w", runDir, parts[i+1], err)
		}
		runSeg := parts[i+2]
		if !strings.HasPrefix(runSeg, "run-") {
			return RunRef{}, fmt.Errorf("runstore: run dir %q: %q missing run- prefix", runDir, runSeg)
		}
		if loop == "" {
			return RunRef{}, fmt.Errorf("runstore: run dir %q: empty loop segment", runDir)
		}
		return RunRef{Loop: loop, Issue: issue, RunTS: strings.TrimPrefix(runSeg, "run-")}, nil
	}
	return RunRef{}, fmt.Errorf("runstore: run dir %q does not match <loop>/issues/<n>/run-<ts> or <loop>/chat-runs/<n>/run-<ts>", runDir)
}
