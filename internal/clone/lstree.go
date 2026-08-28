package clone

import (
	"context"
	"fmt"
	"strings"
)

// TreeEntry is one blob (file) at a git tree: its repo-relative path and blob
// SHA. Only blobs are reported — trees and submodule (commit) entries are
// skipped — so callers get exactly the set of files at the revision.
type TreeEntry struct {
	Path    string
	BlobSHA string
	Mode    string
}

// ListTree lists every file at the given commit-ish, with each file's blob SHA,
// without reading file contents. It shells out to `git ls-tree -r -z <sha>`,
// whose records are NUL-separated "<mode> <type> <sha>\t<path>". Using blob SHAs
// is canonical git plumbing: cheap, order-stable per git, and binary-safe.
func ListTree(ctx context.Context, dir, sha string) ([]TreeEntry, error) {
	if sha == "" {
		return nil, fmt.Errorf("clone.ListTree: empty sha")
	}
	out, err := gitOutputCmdBytes(ctx, dir, "ls-tree", "-r", "-z", sha)
	if err != nil {
		return nil, err
	}
	var entries []TreeEntry
	for _, rec := range strings.Split(string(out), "\x00") {
		if rec == "" {
			continue
		}
		// "<mode> <type> <sha>\t<path>"
		tab := strings.IndexByte(rec, '\t')
		if tab < 0 {
			return nil, fmt.Errorf("clone.ListTree: malformed record %q", rec)
		}
		meta, path := rec[:tab], rec[tab+1:]
		fields := strings.Fields(meta)
		if len(fields) != 3 {
			return nil, fmt.Errorf("clone.ListTree: malformed meta %q", meta)
		}
		mode, typ, blobSHA := fields[0], fields[1], fields[2]
		if typ != "blob" {
			continue // skip trees and submodule commit entries
		}
		entries = append(entries, TreeEntry{Path: path, BlobSHA: blobSHA, Mode: mode})
	}
	return entries, nil
}

// PathExistsAtRef reports whether a single repo-relative path is present as a
// blob at the given commit-ish, without reading any file contents or listing
// the whole tree. It shells out to `git ls-tree <sha> -- <path>`, which prints
// one record when the path exists and nothing when it does not (exit 0 either
// way); a non-zero exit (e.g. an unresolvable ref) surfaces as an error so a
// transient git failure is never mistaken for "absent".
func PathExistsAtRef(ctx context.Context, dir, sha, path string) (bool, error) {
	if sha == "" {
		return false, fmt.Errorf("clone.PathExistsAtRef: empty sha")
	}
	if path == "" {
		return false, fmt.Errorf("clone.PathExistsAtRef: empty path")
	}
	out, err := gitOutputCmdBytes(ctx, dir, "ls-tree", sha, "--", path)
	if err != nil {
		return false, err
	}
	return len(strings.TrimSpace(string(out))) > 0, nil
}
