package envsnap

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// writeTestSnapshot writes a snapshot with a manifest, a code patch and a
// session tree entry.
func writeTestSnapshot(t *testing.T, path string, withCode bool) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	man, _ := json.Marshal(Manifest{Version: manifestVersion, HasCode: withCode, Base: "abc"})
	for _, e := range []struct{ name, body string }{
		{ManifestFile, string(man)},
		{codePatchName, "diff --git a/x b/x\n"},
		{sessionsTarName, "SESSION"},
	} {
		if e.name == codePatchName && !withCode {
			continue
		}
		if err := writeTarFile(tw, e.name, []byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func readSnapshot(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		out[h.Name] = string(b)
	}
}

func TestStripCodeFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "session.tar.gz")
	writeTestSnapshot(t, path, true)
	stripped, err := StripCodeFile(path)
	if err != nil || !stripped {
		t.Fatalf("stripped=%v err=%v", stripped, err)
	}
	got := readSnapshot(t, path)
	if _, ok := got[codePatchName]; ok {
		t.Error("code patch kept")
	}
	if got[sessionsTarName] != "SESSION" {
		t.Errorf("session tree = %q", got[sessionsTarName])
	}
	var man Manifest
	if err := json.Unmarshal([]byte(got[ManifestFile]), &man); err != nil || man.HasCode || man.Base != "abc" {
		t.Errorf("manifest = %+v %v", man, err)
	}
	// Nothing left to strip, a missing file: no-ops, no temp files left.
	if stripped, err := StripCodeFile(path); err != nil || stripped {
		t.Errorf("second strip: %v %v", stripped, err)
	}
	if stripped, err := StripCodeFile(filepath.Join(dir, "missing")); err != nil || stripped {
		t.Errorf("missing file: %v %v", stripped, err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("dir = %v, want only the snapshot", entries)
	}
}
