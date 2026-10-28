// Package sessionsnap packs and unpacks the acpx session store
// ($HOME/.acpx/sessions) as a tar.gz stream. A PV-free worker (issue #1089)
// carries no shared volume, so the session tree that today survives on the
// repo-data PVC subPath is instead snapshotted into the RunStore after a run
// and restored before the next one. The RunStore transports opaque bytes; this
// package is the directory<->stream codec on the worker side.
package sessionsnap

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Pack writes dir as a gzip-compressed tar to w. Paths in the archive are
// relative to dir (dir itself is not an entry), so Unpack restores the tree
// directly under its destination. A missing dir is treated as empty (an agent
// with no session state yet packs to an empty archive rather than failing).
// Only regular files and directories are archived; symlinks and other special
// files are skipped, since the acpx session store contains neither and copying
// them across a trust boundary would be a needless hazard.
func Pack(dir string, w io.Writer) error {
	_, err := PackFiltered(dir, w, nil)
	return err
}

// PackFiltered is Pack with a filter: a regular file or directory whose archive
// name (slash-separated, relative to dir) makes skip return true is left out of
// the archive — a directory together with everything beneath it. The skipped
// names are returned (a directory with a trailing "/") so the caller can report
// them; a filter that drops files without saying so would be a silent fallback.
// A nil skip packs everything.
func PackFiltered(dir string, w io.Writer, skip func(name string) bool) ([]string, error) {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	var skipped []string
	if _, err := os.Stat(dir); err == nil {
		if skipped, err = tarTree(tw, dir, dir, skip); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		// A missing dir is fine (empty archive); other stat errors are not.
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return skipped, gz.Close()
}

// PackEntries writes a gzip-compressed tar of the named entries (files or
// directories, each given relative to base) to w, with archive names relative to
// base so Unpack restores them directly under its destination. Missing entries
// are skipped, so a leader with e.g. no $HOME/.claude.json yet still produces a
// valid archive. Used for the fleet-global Claude credential blob, which spans
// two entries at different depths under $HOME (.claude/ and .claude.json).
func PackEntries(base string, entries []string, w io.Writer) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		root := filepath.Join(base, e)
		if _, err := os.Stat(root); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return err
		}
		if _, err := tarTree(tw, base, root, nil); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// tarTree walks root and writes each regular file and directory to tw with an
// archive name relative to base. The base directory itself (rel ".") is skipped.
// Symlinks and other special files are skipped, since neither the acpx session
// store nor the Claude credential store contains them and copying them across a
// trust boundary would be a needless hazard. A regular file or directory whose
// archive name matches skip is not written (a directory with its whole subtree);
// the skipped names are returned.
func tarTree(tw *tar.Writer, base, root string, skip func(name string) bool) ([]string, error) {
	var skipped []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(base, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		name := filepath.ToSlash(rel)
		switch {
		case info.IsDir():
			if skip != nil && skip(name) {
				skipped = append(skipped, name+"/")
				return filepath.SkipDir
			}
			return tw.WriteHeader(&tar.Header{Name: rel + "/", Mode: 0o700, Typeflag: tar.TypeDir})
		case info.Mode().IsRegular():
			if skip != nil && skip(name) {
				skipped = append(skipped, name)
				return nil
			}
			if err := tw.WriteHeader(&tar.Header{Name: rel, Mode: 0o600, Size: info.Size(), Typeflag: tar.TypeReg}); err != nil {
				return err
			}
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			// Close now rather than defer: Walk stays in this closure for the
			// whole tree, so a deferred close would leak an fd per file.
			//
			// Copy exactly the size the header declared. The session store can
			// still be live while it is packed (acpx's detached queue owner may
			// outlive the worker's acpx client), and a file appended to between
			// Lstat and here would otherwise fail the whole save with "write too
			// long". The prefix taken is a consistent snapshot: acpx rotates past
			// a torn last event-log line on its next open. A file that SHRANK
			// still fails loudly (CopyN returns io.EOF short of the size).
			_, copyErr := io.CopyN(tw, f, info.Size())
			closeErr := f.Close()
			if copyErr != nil {
				return fmt.Errorf("copy %s: %w", rel, copyErr)
			}
			return closeErr
		default:
			return nil
		}
	})
	return skipped, err
}

// Unpack restores a Pack'd tar.gz stream into dest, creating dest and any
// parent dirs. It rejects entries whose path escapes dest (absolute paths or
// ".." traversal), so a malformed or hostile archive cannot write outside the
// session directory.
func Unpack(r io.Reader, dest string) error {
	_, err := UnpackFiltered(r, dest, nil)
	return err
}

// UnpackFiltered is Unpack with a filter: an entry whose cleaned, slash-separated
// name — or any of whose parent directories — makes skip return true is not
// written to dest. The skipped names are returned so the caller can report them:
// a skipped file by name, a skipped directory once with a trailing "/" (its
// contents are not listed). A nil skip restores everything.
func UnpackFiltered(r io.Reader, dest string, skip func(name string) bool) ([]string, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("gzip: %w", err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)

	if err := os.MkdirAll(dest, 0o700); err != nil {
		return nil, err
	}
	var skipped []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return skipped, nil
		}
		if err != nil {
			return nil, fmt.Errorf("tar: %w", err)
		}
		target, err := safeJoin(dest, hdr.Name)
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag == tar.TypeDir || hdr.Typeflag == tar.TypeReg {
			if s, ok := skippedName(filepath.ToSlash(filepath.Clean(hdr.Name)), hdr.Typeflag == tar.TypeDir, skip); ok {
				if !slices.Contains(skipped, s) {
					skipped = append(skipped, s)
				}
				continue
			}
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o700); err != nil {
				return nil, err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				return nil, err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
			if err != nil {
				return nil, err
			}
			if _, err := io.Copy(f, tr); err != nil {
				_ = f.Close()
				return nil, fmt.Errorf("write %s: %w", hdr.Name, err)
			}
			if err := f.Close(); err != nil {
				return nil, err
			}
		default:
			// Ignore anything Pack would not have written.
		}
	}
}

// skippedName reports whether the archive entry name is filtered out by skip,
// either itself or through one of its parent directories, and the name to report
// for it: the outermost skipped directory with a trailing "/", or the entry's own
// name (with "/" when it is a directory). Checking every parent, not just the
// entry, keeps a skipped directory's contents out even when the archive has no
// header for the directory itself.
func skippedName(name string, isDir bool, skip func(name string) bool) (string, bool) {
	if skip == nil {
		return "", false
	}
	parts := strings.Split(name, "/")
	for i := 1; i < len(parts); i++ {
		if dir := strings.Join(parts[:i], "/"); skip(dir) {
			return dir + "/", true
		}
	}
	if !skip(name) {
		return "", false
	}
	if isDir {
		return name + "/", true
	}
	return name, true
}

// safeJoin joins name under base and verifies the result stays within base,
// defeating "../" traversal and absolute-path entries.
func safeJoin(base, name string) (string, error) {
	clean := filepath.Clean(name)
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("sessionsnap: unsafe archive path %q", name)
	}
	target := filepath.Join(base, clean)
	rel, err := filepath.Rel(base, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("sessionsnap: archive path %q escapes destination", name)
	}
	return target, nil
}
