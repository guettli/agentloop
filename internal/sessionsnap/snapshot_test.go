package sessionsnap

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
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
	if err := Pack(src, &buf); err != nil {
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
	if err := Pack(filepath.Join(t.TempDir(), "does-not-exist"), &buf); err != nil {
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

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}
