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

	if _, err := os.Stat(dir); os.IsNotExist(err) {
		// Nothing to pack yet: still emit a valid empty archive.
		if err := tw.Close(); err != nil {
			return err
		}
		return gz.Close()
	}

	walkErr := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if path == dir {
			return nil // skip the root itself; entries are relative to it
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		switch {
		case info.IsDir():
			hdr := &tar.Header{
				Name:     rel + "/",
				Mode:     0o700,
				Typeflag: tar.TypeDir,
			}
			return tw.WriteHeader(hdr)
		case info.Mode().IsRegular():
			hdr := &tar.Header{
				Name:     rel,
				Mode:     0o600,
				Size:     info.Size(),
				Typeflag: tar.TypeReg,
			}
			if err := tw.WriteHeader(hdr); err != nil {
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
			// Symlinks, sockets, devices: skip.
			return nil
		}
	})
	if walkErr != nil {
		return walkErr
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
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
