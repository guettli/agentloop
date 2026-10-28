package sessionsnap

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestPackUnpackRoundTrip proves a session tree survives pack→unpack intact,
// including a nested subdirectory and file contents.
func TestPackUnpackRoundTrip(t *testing.T) {
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "config.json"), "{}")
	writeFile(t, filepath.Join(src, "history", "0001.json"), `{"role":"user"}`)
	writeFile(t, filepath.Join(src, "history", "0002.json"), `{"role":"assistant"}`)

	var buf bytes.Buffer
	if _, err := PackFiltered(src, &buf, nil); err != nil {
		t.Fatalf("Pack: %v", err)
	}

	dest := t.TempDir()
	if err := Unpack(&buf, dest); err != nil {
		t.Fatalf("Unpack: %v", err)
	}
	for _, tc := range []struct{ rel, want string }{
		{"config.json", "{}"},
		{filepath.Join("history", "0001.json"), `{"role":"user"}`},
		{filepath.Join("history", "0002.json"), `{"role":"assistant"}`},
	} {
		got, err := os.ReadFile(filepath.Join(dest, tc.rel))
		if err != nil {
			t.Fatalf("read %s: %v", tc.rel, err)
		}
		if string(got) != tc.want {
			t.Errorf("%s = %q, want %q", tc.rel, got, tc.want)
		}
	}
}

// TestPackMissingDir: a worker with no session state yet packs a valid empty
// archive, and unpacking it just creates the (empty) destination.
func TestPackMissingDir(t *testing.T) {
	var buf bytes.Buffer
	if _, err := PackFiltered(filepath.Join(t.TempDir(), "does-not-exist"), &buf, nil); err != nil {
		t.Fatalf("Pack missing dir: %v", err)
	}
	dest := filepath.Join(t.TempDir(), "restored")
	if err := Unpack(&buf, dest); err != nil {
		t.Fatalf("Unpack empty: %v", err)
	}
	entries, err := os.ReadDir(dest)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("restored dir not empty: %v", entries)
	}
}

// TestUnpackRejectsTraversal: a hostile archive with a "../" entry must not
// write outside the destination.
func TestUnpackRejectsTraversal(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "../escape", Mode: 0o600, Size: 3, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(tw, "bad"); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gz.Close()

	if err := Unpack(&buf, t.TempDir()); err == nil {
		t.Fatal("want error for traversal entry, got nil")
	}
}

// skipDrop filters every entry whose basename starts with "drop".
func skipDrop(name string) bool { return strings.HasPrefix(path.Base(name), "drop") }

// TestPackFilteredSkipsFilesAndSubtrees: a matching file is left out, a matching
// directory is left out with its whole subtree, and both are reported — the
// directory once, with a trailing "/".
func TestPackFilteredSkipsFilesAndSubtrees(t *testing.T) {
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "keep.json"), "{}")
	writeFile(t, filepath.Join(src, "drop.lock"), "x")
	writeFile(t, filepath.Join(src, "nested", "keep.json"), "{}")
	writeFile(t, filepath.Join(src, "nested", "drop.lock"), "x")
	writeFile(t, filepath.Join(src, "dropdir", "inner.json"), "x")

	var buf bytes.Buffer
	skipped, err := PackFiltered(src, &buf, skipDrop)
	if err != nil {
		t.Fatalf("PackFiltered: %v", err)
	}
	slices.Sort(skipped)
	if want := []string{"drop.lock", "dropdir/", "nested/drop.lock"}; !slices.Equal(skipped, want) {
		t.Errorf("skipped = %v, want %v", skipped, want)
	}

	dest := t.TempDir()
	if err := Unpack(&buf, dest); err != nil {
		t.Fatalf("Unpack: %v", err)
	}
	assertTree(t, dest, []string{"keep.json", "nested/keep.json"})
}

// TestUnpackFilteredSkipsFilesAndSubtrees: the restore side of the filter,
// including a file inside a skipped directory that has no header of its own in
// the archive (the parent check, not the directory entry, must keep it out).
func TestUnpackFilteredSkipsFilesAndSubtrees(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range []struct{ name, body string }{
		{"keep.json", "{}"},
		{"drop.lock", "x"},
		{"nested/keep.json", "{}"},
		{"nested/drop.lock", "x"},
		{"dropdir/", ""},
		{"dropdir/inner.json", "x"},
		{"dropnohdr/inner.json", "x"},
	} {
		hdr := &tar.Header{Name: e.name, Mode: 0o600, Size: int64(len(e.body)), Typeflag: tar.TypeReg}
		if strings.HasSuffix(e.name, "/") {
			hdr = &tar.Header{Name: e.name, Mode: 0o700, Typeflag: tar.TypeDir}
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, e.body); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw.Close()
	_ = gz.Close()

	dest := t.TempDir()
	skipped, err := UnpackFiltered(&buf, dest, skipDrop)
	if err != nil {
		t.Fatalf("UnpackFiltered: %v", err)
	}
	slices.Sort(skipped)
	if want := []string{"drop.lock", "dropdir/", "dropnohdr/", "nested/drop.lock"}; !slices.Equal(skipped, want) {
		t.Errorf("skipped = %v, want %v", skipped, want)
	}
	assertTree(t, dest, []string{"keep.json", "nested/keep.json"})
}

// TestPackFilteredNilSkipPacksEverything: a nil filter is plain Pack.
func TestPackFilteredNilSkipPacksEverything(t *testing.T) {
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "drop.lock"), "x")
	var buf bytes.Buffer
	skipped, err := PackFiltered(src, &buf, nil)
	if err != nil {
		t.Fatalf("PackFiltered: %v", err)
	}
	if len(skipped) != 0 {
		t.Errorf("skipped = %v, want none", skipped)
	}
	dest := t.TempDir()
	if err := Unpack(&buf, dest); err != nil {
		t.Fatalf("Unpack: %v", err)
	}
	assertTree(t, dest, []string{"drop.lock"})
}

// assertTree checks that dir holds exactly the given regular files (slash-
// separated, relative to dir).
func assertTree(t *testing.T, dir string, want []string) {
	t.Helper()
	var got []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		got = append(got, filepath.ToSlash(rel))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("restored files = %v, want %v", got, want)
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}
