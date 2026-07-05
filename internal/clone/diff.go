// Diff helpers used by the Web UI's PR-diff view (issue #679). The UI reads
// the diff between a PR's base and head branches from the shared clone-cache
// so the operator can inspect the change on a mobile-friendly page without a
// round-trip to the forge.
//
// The helpers stay small and shell out to git via the existing `git()` wrapper
// so the credential-helper (CredArgs) already handles authentication and
// stdout/stderr get folded into wrapped errors with URL credentials redacted.

package clone

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"github.com/guettli/agentloop/internal/redact"
)

// MaxDiffFileBytes caps the payload of any single side of a diff (old or new
// content). A file whose blob is larger than this is returned with Truncated
// set and empty content: rendering a multi-MB blob in the browser would blow
// out both the API response and the DOM. 512 KiB comfortably covers everyday
// source files.
const MaxDiffFileBytes = 512 * 1024

// FileChange is one entry in a git diff between two SHAs. Additions and
// Deletions are the numstat line counts (-1 -1 for binary files).
type FileChange struct {
	// Path is the file's new path (or the sole path for A/D/M).
	Path string
	// OldPath is set only for renames and copies.
	OldPath string
	// Status is a single letter matching `git diff --raw`: A(dded),
	// M(odified), D(eleted), R(enamed), C(opied), T(ype change), U(nmerged).
	// Renames and copies drop the similarity score suffix.
	Status string
	// Additions and Deletions are the numstat line counts. Both are 0 for a
	// binary file (git reports "-" for binary numstat lines; we translate to
	// 0 and set Binary).
	Additions int
	Deletions int
	// Binary is true when git reports the change as binary.
	Binary bool
}

// FetchRefs runs `git fetch origin refs...` against dir. Callers pass full
// refspec strings (e.g. "refs/heads/main" or a branch name). helperCmd wires
// git-credential for private forges. Refs is deduplicated so a base+head pair
// that happens to name the same branch does not fetch twice.
func FetchRefs(ctx context.Context, dir, helperCmd string, refs ...string) error {
	if dir == "" {
		return fmt.Errorf("clone.FetchRefs: empty dir")
	}
	if len(refs) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(refs))
	uniq := make([]string, 0, len(refs))
	for _, r := range refs {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		if _, ok := seen[r]; ok {
			continue
		}
		seen[r] = struct{}{}
		uniq = append(uniq, r)
	}
	if len(uniq) == 0 {
		return nil
	}
	args := append([]string{"fetch", "--prune", "origin"}, uniq...)
	return git(ctx, dir, CredArgs(helperCmd, args...)...)
}

// MergeBase returns the most recent common ancestor of a and b, matching
// GitHub's three-dot semantics (`git diff a...b`). Empty inputs are an error.
func MergeBase(ctx context.Context, dir, a, b string) (string, error) {
	if a == "" || b == "" {
		return "", fmt.Errorf("clone.MergeBase: empty ref")
	}
	cmd := exec.CommandContext(ctx, "git", "merge-base", a, b)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", fmt.Errorf("git merge-base %s %s: %w\n%s", a, b, err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return "", fmt.Errorf("git merge-base %s %s: %w", a, b, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// ResolveRef translates a rev-spec (branch, tag, SHA) into its full commit
// SHA. Returns the empty string with a non-nil error when git cannot resolve
// the ref.
func ResolveRef(ctx context.Context, dir, ref string) (string, error) {
	if ref == "" {
		return "", fmt.Errorf("clone.ResolveRef: empty ref")
	}
	cmd := exec.CommandContext(ctx, "git", "rev-parse", ref+"^{commit}")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", fmt.Errorf("git rev-parse %s: %w\n%s", ref, err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return "", fmt.Errorf("git rev-parse %s: %w", ref, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// DiffFiles returns the per-file summary of the change from baseSHA to
// headSHA. It parses `git diff --raw -z --numstat` output. Both SHAs must be
// present in dir's object database.
func DiffFiles(ctx context.Context, dir, baseSHA, headSHA string) ([]FileChange, error) {
	if baseSHA == "" || headSHA == "" {
		return nil, fmt.Errorf("clone.DiffFiles: empty SHA")
	}
	// --raw carries the per-file status (rename score, add/delete markers);
	// --numstat carries the +/- line counts. Both are asked for in the same
	// invocation so ordering matches: git prints the raw block first, then a
	// blank line, then the numstat block.
	//
	// -z uses NUL separators so paths with newlines/spaces do not confuse
	// parsing. Renames use two paths per raw entry (old \0 new).
	cmd := exec.CommandContext(ctx, "git", "diff", "--raw", "--numstat", "-z", "-M", baseSHA, headSHA)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return nil, fmt.Errorf("git diff %s..%s: %w\n%s", baseSHA, headSHA, err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, fmt.Errorf("git diff %s..%s: %w", baseSHA, headSHA, err)
	}
	return parseDiffRawNumstatZ(out)
}

// parseDiffRawNumstatZ parses the combined `--raw --numstat -z` output. Under
// -z, each raw entry is `:<oldmode> <newmode> <oldsha> <newsha> <status>\0
// <path>\0[<path2>\0]` and each numstat entry is `<add>\t<del>\t<path>\0` for
// add/mod/del or `<add>\t<del>\t\0<old>\0<new>\0` for rename/copy. The raw
// block runs to completion first (every entry starts with a colon), then the
// numstat block follows without a separator.
func parseDiffRawNumstatZ(out []byte) ([]FileChange, error) {
	changes := make([]FileChange, 0)
	i := 0
	// Raw section: each entry starts with ":". Under -z, the status field is
	// followed by a NUL (not a TAB) before the first path.
	for i < len(out) && out[i] == ':' {
		// Locate the NUL that terminates the header + status.
		nul := indexByte(out, i, 0)
		if nul < 0 {
			return nil, fmt.Errorf("clone.DiffFiles: malformed raw header (missing NUL): %q", safeSnippet(out, i))
		}
		header := string(out[i+1 : nul]) // drop leading ":"
		// header layout: "<oldmode> <newmode> <oldsha> <newsha> <status>"
		fields := strings.Fields(header)
		if len(fields) < 5 {
			return nil, fmt.Errorf("clone.DiffFiles: raw header has %d fields: %q", len(fields), header)
		}
		status := fields[4]
		// A rename/copy status is R100/C75 etc. Drop the similarity score so
		// the API surface stays a single letter.
		firstLetter := status
		if len(status) > 0 {
			firstLetter = status[:1]
		}
		i = nul + 1

		// First path.
		nul1 := indexByte(out, i, 0)
		if nul1 < 0 {
			return nil, fmt.Errorf("clone.DiffFiles: raw entry missing NUL after path")
		}
		path1 := string(out[i:nul1])
		i = nul1 + 1

		var path2 string
		if firstLetter == "R" || firstLetter == "C" {
			nul2 := indexByte(out, i, 0)
			if nul2 < 0 {
				return nil, fmt.Errorf("clone.DiffFiles: rename entry missing second path")
			}
			path2 = string(out[i:nul2])
			i = nul2 + 1
		}

		fc := FileChange{Status: firstLetter}
		if path2 != "" {
			fc.OldPath = path1
			fc.Path = path2
		} else {
			fc.Path = path1
		}
		changes = append(changes, fc)
	}

	// Numstat block: <add>\t<del>\t<path>[\0<oldpath>\0<newpath>]\0 per entry.
	// For adds/mods/dels we read up to the next NUL. For renames the sequence
	// is add\tdel\t\0oldpath\0newpath\0 — the tab-terminated path is empty
	// and two NUL-separated paths follow.
	idx := 0
	for i < len(out) {
		// Locate the two tabs terminating the numeric fields.
		tab1 := indexByte(out, i, '\t')
		if tab1 < 0 {
			break
		}
		tab2 := indexByte(out, tab1+1, '\t')
		if tab2 < 0 {
			return nil, fmt.Errorf("clone.DiffFiles: numstat entry missing second tab")
		}
		addStr := string(out[i:tab1])
		delStr := string(out[tab1+1 : tab2])
		i = tab2 + 1

		// Peek to see whether it is the "\0old\0new\0" rename shape or a
		// single "<path>\0" entry.
		if i < len(out) && out[i] == 0 {
			// rename: skip the empty tab-terminated path, read old, new
			i++
			nul1 := indexByte(out, i, 0)
			if nul1 < 0 {
				return nil, fmt.Errorf("clone.DiffFiles: rename numstat missing old path terminator")
			}
			i = nul1 + 1
			nul2 := indexByte(out, i, 0)
			if nul2 < 0 {
				return nil, fmt.Errorf("clone.DiffFiles: rename numstat missing new path terminator")
			}
			i = nul2 + 1
		} else {
			nul := indexByte(out, i, 0)
			if nul < 0 {
				return nil, fmt.Errorf("clone.DiffFiles: numstat entry missing path terminator")
			}
			i = nul + 1
		}

		if idx >= len(changes) {
			return nil, fmt.Errorf("clone.DiffFiles: numstat/raw entry count mismatch")
		}
		if addStr == "-" || delStr == "-" {
			changes[idx].Binary = true
		} else {
			addN, err := strconv.Atoi(addStr)
			if err != nil {
				return nil, fmt.Errorf("clone.DiffFiles: bad addition count %q: %w", addStr, err)
			}
			delN, err := strconv.Atoi(delStr)
			if err != nil {
				return nil, fmt.Errorf("clone.DiffFiles: bad deletion count %q: %w", delStr, err)
			}
			changes[idx].Additions = addN
			changes[idx].Deletions = delN
		}
		idx++
	}
	return changes, nil
}

// FileContentAt returns the blob content of path at sha. Returns (nil, nil)
// when the file does not exist at that revision (e.g. the base side of an
// added file, or the head side of a deleted file) or when it exceeds
// MaxDiffFileBytes. maxBytes==0 uses MaxDiffFileBytes. Callers use the second
// return to distinguish "file present but too large" (true) from "not
// present" (false); a nil error is returned in both cases.
func FileContentAt(ctx context.Context, dir, sha, path string) (content []byte, tooLarge bool, err error) {
	if sha == "" || path == "" {
		return nil, false, nil
	}
	// Ask for the size first so we can bail before streaming a huge blob into
	// memory. `git cat-file -s :<sha>:<path>` is not a valid form; use
	// rev-parse to resolve then cat-file -s <blobsha>.
	blob, err := revParse(ctx, dir, sha+":"+path)
	if err != nil {
		// A missing file at this revision is not fatal — the diff caller
		// wants an empty side. rev-parse returns exit 128 for this.
		return nil, false, nil
	}
	sizeStr, err := gitOutputCmd(ctx, dir, "cat-file", "-s", blob)
	if err != nil {
		return nil, false, err
	}
	size, err := strconv.ParseInt(strings.TrimSpace(sizeStr), 10, 64)
	if err != nil {
		return nil, false, fmt.Errorf("clone.FileContentAt: parse blob size %q: %w", sizeStr, err)
	}
	if size > int64(MaxDiffFileBytes) {
		return nil, true, nil
	}
	data, err := gitOutputCmdBytes(ctx, dir, "cat-file", "blob", blob)
	if err != nil {
		return nil, false, err
	}
	return data, false, nil
}

// revParse returns the sha of a rev-spec, or "" and an error when git cannot
// resolve it. Distinct from ResolveRef in that it does not append the
// ^{commit} suffix and so accepts blob paths ("SHA:path").
func revParse(ctx context.Context, dir, spec string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--verify", "--quiet", spec)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func gitOutputCmd(ctx context.Context, dir string, args ...string) (string, error) {
	b, err := gitOutputCmdBytes(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func gitOutputCmdBytes(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			safe := make([]string, len(args))
			for i, a := range args {
				safe[i] = redact.URLCredentials(a)
			}
			return nil, fmt.Errorf("git %s: %w\n%s", strings.Join(safe, " "), err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}

func indexByte(b []byte, from int, c byte) int {
	for i := from; i < len(b); i++ {
		if b[i] == c {
			return i
		}
	}
	return -1
}

func safeSnippet(b []byte, from int) string {
	end := from + 32
	if end > len(b) {
		end = len(b)
	}
	return string(b[from:end])
}
