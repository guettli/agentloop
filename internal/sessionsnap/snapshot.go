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
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	if _, err := os.Stat(dir); err == nil {
		if err := tarTree(tw, dir, dir); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		// A missing dir is fine (empty archive); other stat errors are not.
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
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
		if err := tarTree(tw, base, root); err != nil {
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
// trust boundary would be a needless hazard.
func tarTree(tw *tar.Writer, base, root string) error {
	return filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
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
		switch {
		case info.IsDir():
			return tw.WriteHeader(&tar.Header{Name: rel + "/", Mode: 0o700, Typeflag: tar.TypeDir})
		case info.Mode().IsRegular():
			if err := tw.WriteHeader(&tar.Header{Name: rel, Mode: 0o600, Size: info.Size(), Typeflag: tar.TypeReg}); err != nil {
				return err
			}
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			// Close now rather than defer: Walk stays in this closure for the
			// whole tree, so a deferred close would leak an fd per file.
			_, copyErr := io.Copy(tw, f)
			closeErr := f.Close()
			if copyErr != nil {
				return fmt.Errorf("copy %s: %w", rel, copyErr)
			}
			return closeErr
		default:
			return nil
		}
	})
}

// Unpack restores a Pack'd tar.gz stream into dest, creating dest and any
// parent dirs. It rejects entries whose path escapes dest (absolute paths or
// ".." traversal), so a malformed or hostile archive cannot write outside the
// session directory.
func Unpack(r io.Reader, dest string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("gzip: %w", err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)

	if err := os.MkdirAll(dest, 0o700); err != nil {
		return err
	}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("tar: %w", err)
		}
		target, err := safeJoin(dest, hdr.Name)
		if err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				_ = f.Close()
				return fmt.Errorf("write %s: %w", hdr.Name, err)
			}
			if err := f.Close(); err != nil {
				return err
			}
		default:
			// Ignore anything Pack would not have written.
		}
	}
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
