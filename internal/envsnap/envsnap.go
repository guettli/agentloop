// Package envsnap packs and unpacks a worker's *environment* — the acpx session
// store ($HOME/.acpx/sessions), the agent's own transcript store (Claude's
// $HOME/.claude/projects) and a replayable snapshot of the agent's
// working-tree delta — as a single tar.gz stream (issue #1200).
//
// A PV-free (grpc-backend) worker carries no shared volume: its clone is created
// fresh each run and $HOME is a per-Pod emptyDir. So when a worker is killed at
// its deadline, both the code the agent wrote and its loaded acpx conversation
// are lost unless they were explicitly pushed to the RunStore. The sessionsnap
// package already round-trips the session tree; envsnap extends that to the
// working tree so a resumed run continues from where the killed one stopped
// instead of restarting from zero.
//
// # Code capture
//
// Rather than a bundle-plus-stash pair, the code delta is captured as one
// 3-way-applicable binary patch: the diff from the branch's forge base
// (@{upstream}) to a throwaway commit whose tree is the current index after
// `git add -A`. This single mechanism covers committed-but-unpushed history,
// staged and unstaged edits, new files and deletions alike — whatever the agent
// changed relative to the base it was handed. Intermediate local-commit
// granularity is intentionally collapsed: what a resumed run needs is the final
// tree plus the conversation, and the agent commits properly once it finishes.
//
// On restore the patch is applied to the fresh clone with `git apply --3way`,
// so base-branch commits that landed while the run was in flight merge cleanly.
// A genuine conflict (the agent and the base changed the same lines during a
// long run against a busy base branch) cannot be replayed onto the advanced
// tip; rather than escalate to a human and discard the whole resume, Unpack
// rolls the clone back to its pristine base checkout and reports ConflictError.
// The already-restored session is kept, so the caller resumes the conversation
// on a clean tree: the agent re-adopts its pushed PR branch and rebuilds the
// uncommitted tail, and its committed work is safe on the remote regardless.
package envsnap

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/guettli/agentloop/internal/sessionsnap"
)

// ManifestFile is the first entry in the archive; it records what the snapshot
// carries so Unpack can route the rest without guessing.
const ManifestFile = "manifest.json"

// sessionsTarName and codePatchName are the in-archive locations of the acpx
// session tree (itself a sessionsnap tar.gz, reusing that vetted codec) and the
// code delta patch.
const (
	sessionsTarName    = "sessions.tar.gz"
	transcriptsTarName = "transcripts.tar.gz"
	codePatchName      = "code/delta.patch"
)

// DefaultMaxTranscriptBytes caps the packed (gzipped) agent transcript tree. A
// session's own Claude transcripts are a few MB; the cap only guards the gRPC
// transfer and the worker's memory against a runaway tree. On exceed the
// transcripts are dropped (PackResult.TranscriptsSkipped) and the acpx session
// tree and code delta are still captured.
const DefaultMaxTranscriptBytes = 64 << 20 // 64 MiB

// isProcessLocal reports whether a session-store entry is process-local state of
// the acpx that wrote it, never valid in another Pod:
//
//   - `<id>.stream.lock` (the session turn lock, also used for the
//     `ensure:<hash>` ensure lock) and the `<lock>.guard` beside each one; both
//     record their owner as pid + process birth identity, including the owner's
//     pid namespace;
//   - `<lock>.reclaim`, the directory fs-safe's sidecar lock mkdirs while it
//     reclaims a stale guard — left behind by a kill mid-reclaim, it makes every
//     later acquirer wait on it, the same hang;
//   - the `acpx-write-*` and `session-turn-*` temp directories acpx stages an
//     atomic write or a lock publish in, garbage once their writer is gone.
//
// Such a lock is meaningless outside the Pod that wrote it, and on the SAME node
// it is poison (issue #1494): acpx 0.19.2 cannot tell whether an owner in a
// foreign pid namespace has exited (the boot id matches, the pid namespace does
// not — compareLinuxScope answers "unknown"), so it never reclaims the lock and
// acquireSessionTurn retries forever. A snapshot taken while acpx still held a
// turn — the wind-down save races the detached queue owner, and a
// session-setup timeout kills ensure while it holds its own ensure lock — made
// every later `sessions ensure --model` on that session hang until the
// session-setup timeout, and each failed attempt re-saved the lock.
//
// Nothing in a restored worker can be the owner, so none of this is carried
// across a snapshot: dropped on Pack, and dropped again on Unpack so snapshots
// already written with it heal on their next restore. The acpx session store is
// flat, so only basenames are matched.
func isProcessLocal(name string) bool {
	base := path.Base(name)
	for _, suffix := range []string{".lock", ".lock.guard", ".lock.reclaim", ".lock.guard.reclaim"} {
		if strings.HasSuffix(base, suffix) {
			return true
		}
	}
	return strings.HasPrefix(base, "acpx-write-") || strings.HasPrefix(base, "session-turn-")
}

// DefaultMaxCodeBytes caps the code delta patch so a stray build directory the
// agent forgot to gitignore cannot blow up the gRPC transfer. On exceed the
// session tree is still captured and the code blob is dropped (Result.CodeSkipped
// records it) — losing the code is bad, losing the conversation too is worse.
const DefaultMaxCodeBytes = 64 << 20 // 64 MiB

// Manifest is the archive's self-description.
type Manifest struct {
	// Version is the envsnap format version, for forward compatibility.
	Version int `json:"version"`
	// HasCode is true when the archive carries a code delta patch.
	HasCode bool `json:"hasCode"`
	// CodeSkipped is true when a code delta existed but exceeded the size cap
	// and was dropped; CodeSkipReason explains why.
	CodeSkipped    bool   `json:"codeSkipped,omitempty"`
	CodeSkipReason string `json:"codeSkipReason,omitempty"`
	// Base is the forge base commit (@{upstream}) the delta is relative to,
	// recorded for diagnostics.
	Base string `json:"base,omitempty"`
}

const manifestVersion = 1

// PackOptions configures Pack.
type PackOptions struct {
	// SessionsDir is the acpx session store ($HOME/.acpx/sessions). A missing
	// dir packs to an empty session tree (a first run has no session yet).
	SessionsDir string
	// CloneDir is the agent's git clone. When empty the code delta is skipped
	// and only the session tree is packed.
	CloneDir string
	// MaxCodeBytes caps the code delta patch; 0 uses DefaultMaxCodeBytes.
	MaxCodeBytes int64
	// TranscriptsDir is the agent's own conversation store, the half of a
	// session that lives outside acpx: for Claude, $HOME/.claude/projects, where
	// claude-agent-acp keeps the <session-id>.jsonl that acpx's session/resume
	// loads. Without it a restored acpx record points at a transcript the fresh
	// worker does not have, resume answers "Resource not found" and acpx
	// silently starts a new conversation. Empty skips it; a missing dir packs
	// to an empty tree.
	TranscriptsDir string
	// MaxTranscriptBytes caps the packed transcript tree; 0 uses
	// DefaultMaxTranscriptBytes.
	MaxTranscriptBytes int64
}

// PackResult reports what Pack captured, for the caller to log (no silent
// truncation — a dropped code blob is always surfaced).
type PackResult struct {
	// HasCode is true when a code delta patch was written.
	HasCode bool
	// CodeBytes is the size of the code delta patch (0 when none/skipped).
	CodeBytes int64
	// CodeSkipped is true when a code delta existed but was dropped for size.
	CodeSkipped bool
	// CodeSkipReason explains a skip.
	CodeSkipReason string
	// Base is the forge base the delta was taken against.
	Base string
	// DroppedLocks lists the acpx process locks (and other process-local
	// entries, see isProcessLocal) left out of the session tree, relative to
	// SessionsDir, for the caller to log.
	DroppedLocks []string
	// TranscriptBytes is the size of the packed transcript tree (0 when
	// TranscriptsDir is empty or the tree was dropped).
	TranscriptBytes int64
	// TranscriptsSkipped is true when the packed transcript tree exceeded
	// MaxTranscriptBytes and was dropped; TranscriptsSkipReason explains why.
	TranscriptsSkipped    bool
	TranscriptsSkipReason string
}

// ConflictError is returned by Unpack when the code patch does not apply cleanly
// onto the fresh clone — typically a merge conflict against base-branch commits
// that landed while the run was in flight. Before returning it Unpack rolls the
// clone back to its pristine base checkout, so it signals "the code delta was
// dropped; resume session-only on a clean tree", not a broken working tree the
// caller must escalate.
type ConflictError struct {
	Detail string
}

func (e *ConflictError) Error() string {
	return "envsnap: code snapshot did not replay cleanly onto the fresh clone: " + e.Detail
}

// Pack writes a combined environment snapshot (session tree + code delta) as a
// gzip-compressed tar to w. The manifest is written first so Unpack can read it
// from the stream head. The whole session tree is streamed, never buffered; only
// the (size-capped) code patch is held in memory.
func Pack(ctx context.Context, w io.Writer, opt PackOptions) (PackResult, error) {
	maxCode := opt.MaxCodeBytes
	if maxCode <= 0 {
		maxCode = DefaultMaxCodeBytes
	}

	var res PackResult
	man := Manifest{Version: manifestVersion}

	// Build the code delta first so the manifest can declare it up front.
	var patch []byte
	if opt.CloneDir != "" {
		p, base, err := captureCodeDelta(ctx, opt.CloneDir)
		if err != nil {
			return res, fmt.Errorf("envsnap: capture code delta: %w", err)
		}
		man.Base = base
		res.Base = base
		switch {
		case len(p) == 0:
			// No delta — a clean tree (or a run that committed and pushed).
		case int64(len(p)) > maxCode:
			man.CodeSkipped = true
			man.CodeSkipReason = fmt.Sprintf("code delta %d bytes exceeds cap %d", len(p), maxCode)
			res.CodeSkipped = true
			res.CodeSkipReason = man.CodeSkipReason
		default:
			patch = p
			man.HasCode = true
			res.HasCode = true
			res.CodeBytes = int64(len(p))
		}
	}

	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)

	manBytes, err := json.Marshal(man)
	if err != nil {
		return res, fmt.Errorf("envsnap: marshal manifest: %w", err)
	}
	if err := writeTarFile(tw, ManifestFile, manBytes); err != nil {
		return res, err
	}
	if man.HasCode {
		if err := writeTarFile(tw, codePatchName, patch); err != nil {
			return res, err
		}
	}
	if opt.SessionsDir != "" {
		// Reuse the sessionsnap codec for the session tree, nested as one entry.
		// A session store is conversation JSON, small enough to buffer — the same
		// in-memory tar.gz pattern the credential path already uses.
		var sessBuf bytes.Buffer
		dropped, err := sessionsnap.PackFiltered(opt.SessionsDir, &sessBuf, isProcessLocal)
		if err != nil {
			return res, fmt.Errorf("envsnap: pack sessions: %w", err)
		}
		res.DroppedLocks = dropped
		if err := writeTarFile(tw, sessionsTarName, sessBuf.Bytes()); err != nil {
			return res, err
		}
	}
	if opt.TranscriptsDir != "" {
		maxTr := opt.MaxTranscriptBytes
		if maxTr <= 0 {
			maxTr = DefaultMaxTranscriptBytes
		}
		// The cap is enforced while packing, so a runaway tree never buffers
		// past maxTr+1 bytes in the worker's memory.
		trBuf := &cappedBuffer{max: maxTr}
		_, err := sessionsnap.PackFiltered(opt.TranscriptsDir, trBuf, nil)
		switch {
		case errors.Is(err, errCapExceeded):
			res.TranscriptsSkipped = true
			res.TranscriptsSkipReason = fmt.Sprintf("packed transcripts exceed cap %d bytes", maxTr)
		case err != nil:
			return res, fmt.Errorf("envsnap: pack transcripts: %w", err)
		default:
			res.TranscriptBytes = int64(trBuf.Len())
			if err := writeTarFile(tw, transcriptsTarName, trBuf.Bytes()); err != nil {
				return res, err
			}
		}
	}

	if err := tw.Close(); err != nil {
		return res, fmt.Errorf("envsnap: close tar: %w", err)
	}
	if err := gz.Close(); err != nil {
		return res, fmt.Errorf("envsnap: close gzip: %w", err)
	}
	return res, nil
}

// errCapExceeded is returned by cappedBuffer once a write would pass its cap.
var errCapExceeded = errors.New("envsnap: size cap exceeded")

// cappedBuffer is a bytes.Buffer that refuses to grow past max bytes.
type cappedBuffer struct {
	bytes.Buffer
	max int64
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if int64(b.Len())+int64(len(p)) > b.max {
		return 0, errCapExceeded
	}
	return b.Buffer.Write(p)
}

// UnpackOptions configures Unpack.
type UnpackOptions struct {
	// SessionsDir is where the acpx session tree is restored.
	SessionsDir string
	// TranscriptsDir is where the agent transcript tree is restored (see
	// PackOptions.TranscriptsDir). Empty ignores it, as does an older snapshot
	// that carries none.
	TranscriptsDir string
	// CloneDir is the fresh clone the code delta is replayed onto. When empty
	// the code delta (if any) is ignored.
	CloneDir string
}

// UnpackResult reports what Unpack restored, for the caller to log.
type UnpackResult struct {
	// DroppedLocks lists the acpx process locks found in the snapshot's session
	// tree and not restored (see isProcessLocal), relative to SessionsDir. Non-empty
	// only for a snapshot written before Pack started dropping them.
	DroppedLocks []string
}

// Unpack restores an envsnap stream: the session tree into SessionsDir and, when
// present, the code delta onto CloneDir via `git apply --3way`. A replay
// conflict is returned as *ConflictError; the result is valid alongside it,
// since the session tree is restored before the code delta is replayed.
func Unpack(ctx context.Context, r io.Reader, opt UnpackOptions) (UnpackResult, error) {
	var res UnpackResult
	gz, err := gzip.NewReader(r)
	if err != nil {
		return res, fmt.Errorf("envsnap: open gzip: %w", err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)

	var patch []byte
	var haveManifest bool
	var man Manifest

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return res, fmt.Errorf("envsnap: read tar: %w", err)
		}
		name := filepath.ToSlash(filepath.Clean(hdr.Name))
		switch name {
		case ManifestFile:
			b, err := io.ReadAll(tr)
			if err != nil {
				return res, fmt.Errorf("envsnap: read manifest: %w", err)
			}
			if err := json.Unmarshal(b, &man); err != nil {
				return res, fmt.Errorf("envsnap: parse manifest: %w", err)
			}
			haveManifest = true
		case codePatchName:
			b, err := io.ReadAll(tr)
			if err != nil {
				return res, fmt.Errorf("envsnap: read code patch: %w", err)
			}
			patch = b
		case sessionsTarName:
			if opt.SessionsDir == "" {
				continue
			}
			dropped, err := sessionsnap.UnpackFiltered(tr, opt.SessionsDir, isProcessLocal)
			if err != nil {
				return res, fmt.Errorf("envsnap: unpack sessions: %w", err)
			}
			res.DroppedLocks = dropped
		case transcriptsTarName:
			if opt.TranscriptsDir == "" {
				continue
			}
			if err := sessionsnap.Unpack(tr, opt.TranscriptsDir); err != nil {
				return res, fmt.Errorf("envsnap: unpack transcripts: %w", err)
			}
		default:
			// Unknown entry from a newer format: ignore for forward compat.
		}
	}
	if !haveManifest {
		return res, fmt.Errorf("envsnap: archive has no %s", ManifestFile)
	}

	if len(patch) > 0 && opt.CloneDir != "" {
		if err := applyCodeDelta(ctx, opt.CloneDir, patch); err != nil {
			return res, err
		}
	}
	return res, nil
}

// captureCodeDelta stages the whole worktree (`git add -A`) and returns a binary
// patch of the agent's changes relative to the branch's forge base, plus the
// base commit. An empty patch (nil) means the tree matches the base. The index
// mutation is deliberate and harmless: the worker Pod is about to be discarded.
func captureCodeDelta(ctx context.Context, dir string) (patch []byte, base string, err error) {
	base, err = gitOut(ctx, dir, "rev-parse", "@{upstream}")
	if err != nil {
		// No upstream configured (unexpected for a fresh clone): fall back to
		// HEAD so the delta at least captures uncommitted work.
		base, err = gitOut(ctx, dir, "rev-parse", "HEAD")
		if err != nil {
			return nil, "", fmt.Errorf("resolve base commit: %w", err)
		}
	}
	if _, err := gitOut(ctx, dir, "add", "-A"); err != nil {
		return nil, "", fmt.Errorf("git add -A: %w", err)
	}
	tree, err := gitOut(ctx, dir, "write-tree")
	if err != nil {
		return nil, "", fmt.Errorf("git write-tree: %w", err)
	}
	// A throwaway commit whose parent is the base makes `git diff base..wip`
	// the agent's full delta whether it committed locally or not.
	wip, err := gitOut(ctx, dir, "commit-tree", tree, "-p", base, "-m", "agentloop wip snapshot")
	if err != nil {
		return nil, "", fmt.Errorf("git commit-tree: %w", err)
	}
	out, err := gitOutRaw(ctx, dir, "diff", "--binary", base, wip)
	if err != nil {
		return nil, "", fmt.Errorf("git diff: %w", err)
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return nil, base, nil
	}
	return out, base, nil
}

// applyCodeDelta replays the captured patch onto the fresh clone. `git apply
// --3way` applies cleanly when the base is unchanged and does a 3-way merge when
// base-branch commits landed meanwhile; a real conflict against base-branch
// drift leaves the patch unapplied (or half-applied with conflict markers). In
// that case the clone is rolled back to its pristine base checkout and a
// *ConflictError is returned so the caller resumes session-only on a clean tree.
// --index leaves a clean result staged, matching the `git add -A` state the
// agent was in. A failure to even run git (missing binary, I/O) is a broken
// worker environment rather than drift and is surfaced as-is.
func applyCodeDelta(ctx context.Context, dir string, patch []byte) error {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "apply", "--3way", "--index", "--binary", "--whitespace=nowarn")
	cmd.Stdin = bytes.NewReader(patch)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return fmt.Errorf("envsnap: run git apply: %w", err)
	}
	// git ran and rejected the patch: undo any partial `git apply --index`
	// (staged hunks, conflict markers, files it added) so the resumed run sees a
	// clean base checkout instead of a half-merged tree.
	resetCloneToBase(ctx, dir)
	return &ConflictError{Detail: strings.TrimSpace(stderr.String())}
}

// resetCloneToBase restores the fresh clone to its pristine, freshly-cloned
// state (HEAD is still the base-branch tip; a failed `git apply` never commits).
// Best-effort: the reset runs on the conflict path where the alternative is
// discarding the resume entirely, so a failing cleanup command must not mask the
// ConflictError the caller needs to see.
func resetCloneToBase(ctx context.Context, dir string) {
	_, _ = gitOut(ctx, dir, "reset", "--hard")
	_, _ = gitOut(ctx, dir, "clean", "-fd")
}

// --- tar helpers ---

func writeTarFile(tw *tar.Writer, name string, data []byte) error {
	if err := tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg,
		Name:     name,
		Mode:     0o600,
		Size:     int64(len(data)),
	}); err != nil {
		return fmt.Errorf("envsnap: write tar header %s: %w", name, err)
	}
	if _, err := tw.Write(data); err != nil {
		return fmt.Errorf("envsnap: write tar body %s: %w", name, err)
	}
	return nil
}

// --- git helpers ---

// gitEnv gives commit-tree a deterministic identity so it never falls back to a
// missing user.name/user.email config on a bare worker.
func gitEnv() []string {
	return append(os.Environ(),
		"GIT_AUTHOR_NAME=agentloop",
		"GIT_AUTHOR_EMAIL=agentloop@localhost",
		"GIT_COMMITTER_NAME=agentloop",
		"GIT_COMMITTER_EMAIL=agentloop@localhost",
	)
}

func gitOutRaw(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = gitEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func gitOut(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := gitOutRaw(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// StripCodeFile rewrites the snapshot at path without its code delta, keeping
// the session tree, so the next restore resumes the conversation on the fresh
// clone as it is. A developer handback (#1516 B3) uses it: the branch already
// carries the developer's commits, and replaying an older agent delta over
// them would mix stale edits in. A missing file is not an error. The rewrite
// goes to a temp file renamed over path, so a reader never sees half of it.
func StripCodeFile(path string) (stripped bool, err error) {
	in, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = in.Close() }()
	gzr, err := gzip.NewReader(in)
	if err != nil {
		return false, fmt.Errorf("envsnap: open %s: %w", path, err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".strip-*")
	if err != nil {
		return false, err
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	gzw := gzip.NewWriter(tmp)
	tw := tar.NewWriter(gzw)
	tr := tar.NewReader(gzr)
	for {
		hdr, rerr := tr.Next()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return false, fmt.Errorf("envsnap: read %s: %w", path, rerr)
		}
		switch hdr.Name {
		case codePatchName:
			stripped = true
			continue
		case ManifestFile:
			b, rerr := io.ReadAll(tr)
			if rerr != nil {
				return false, rerr
			}
			var man Manifest
			if err := json.Unmarshal(b, &man); err != nil {
				return false, fmt.Errorf("envsnap: manifest of %s: %w", path, err)
			}
			if man.HasCode {
				stripped = true
			}
			man.HasCode = false
			out, merr := json.Marshal(man)
			if merr != nil {
				return false, merr
			}
			if err := writeTarFile(tw, ManifestFile, out); err != nil {
				return false, err
			}
			continue
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return false, err
		}
		if _, err := io.Copy(tw, tr); err != nil {
			return false, err
		}
	}
	if !stripped {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return false, nil
	}
	if err := tw.Close(); err != nil {
		return false, err
	}
	if err := gzw.Close(); err != nil {
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return false, err
	}
	return true, nil
}
