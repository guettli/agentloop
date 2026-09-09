package webui

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/loop"
	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// uploadAttachmentAs POSTs a single file to the loop's attachment endpoint as
// the given user, returning the response recorder.
func uploadAttachmentAs(t *testing.T, s *Server, user, loopName, filename, contentType string, data []byte) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	hdr := textproto.MIMEHeader{}
	hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, attachmentFormField, filename))
	if contentType != "" {
		hdr.Set("Content-Type", contentType)
	}
	part, err := mw.CreatePart(hdr)
	if err != nil {
		t.Fatalf("CreatePart: %v", err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatalf("write part: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}

	r := httptest.NewRequest(http.MethodPost, "/api/v1/loops/"+loopName+"/attachments", &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	if user != "" {
		sess, err := s.cfg.Store.NewSession(user, time.Hour, s.now())
		if err != nil {
			t.Fatal(err)
		}
		r.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func TestUploadAttachmentHappyPath(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")

	data := []byte("\x89PNG\r\n\x1a\n fake png bytes")
	w := uploadAttachmentAs(t, s, "alice", "demo", "screenshot.png", "image/png", data)
	if w.Code != http.StatusCreated {
		t.Fatalf("status %d, want 201 — body=%s", w.Code, w.Body.String())
	}
	var got attachmentUploadResponse
	decode(t, w, &got)

	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	wantURL := fmt.Sprintf("%s/attachments/%s/screenshot.png", loop.UILinkBaseURL, hash)
	if got.URL != wantURL {
		t.Errorf("url = %q, want %q", got.URL, wantURL)
	}
	if got.Filename != "screenshot.png" {
		t.Errorf("filename = %q", got.Filename)
	}
	if got.ContentType != "image/png" {
		t.Errorf("contentType = %q, want image/png", got.ContentType)
	}
	if got.Size != int64(len(data)) {
		t.Errorf("size = %d, want %d", got.Size, len(data))
	}

	dest := filepath.Join(s.attachmentsRoot(), hash, "screenshot.png")
	stored, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("stored file not found: %v", err)
	}
	if !bytes.Equal(stored, data) {
		t.Errorf("stored bytes differ from upload")
	}
}

func TestUploadAttachmentDedup(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")

	data := []byte("identical content")
	w1 := uploadAttachmentAs(t, s, "alice", "demo", "a.txt", "text/plain", data)
	if w1.Code != http.StatusCreated {
		t.Fatalf("first upload status %d — body=%s", w1.Code, w1.Body.String())
	}
	var r1 attachmentUploadResponse
	decode(t, w1, &r1)

	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	dest := filepath.Join(s.attachmentsRoot(), hash, "a.txt")
	info1, err := os.Stat(dest)
	if err != nil {
		t.Fatalf("stat after first upload: %v", err)
	}

	// Same bytes, same name → same content-addressed path, write skipped.
	w2 := uploadAttachmentAs(t, s, "alice", "demo", "a.txt", "text/plain", data)
	if w2.Code != http.StatusCreated {
		t.Fatalf("second upload status %d — body=%s", w2.Code, w2.Body.String())
	}
	var r2 attachmentUploadResponse
	decode(t, w2, &r2)
	if r1.URL != r2.URL {
		t.Errorf("dedup produced different URLs: %q vs %q", r1.URL, r2.URL)
	}
	info2, err := os.Stat(dest)
	if err != nil {
		t.Fatalf("stat after second upload: %v", err)
	}
	if !info1.ModTime().Equal(info2.ModTime()) {
		t.Errorf("dedup rewrote the file (modtime changed) — want skipped write")
	}
}

func TestUploadAttachmentTooLarge(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")

	data := bytes.Repeat([]byte("x"), maxAttachmentBytes+1)
	w := uploadAttachmentAs(t, s, "alice", "demo", "big.bin", "application/octet-stream", data)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d, want 413 — body=%s", w.Code, w.Body.String())
	}
}

func TestUploadAttachmentAuth(t *testing.T) {
	t.Run("no session", func(t *testing.T) {
		s, _, _ := newActionTestServer(t)
		connectForge(t, s, "alice", "alice")
		w := uploadAttachmentAs(t, s, "", "demo", "a.txt", "text/plain", []byte("hi"))
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("status %d, want 401 — body=%s", w.Code, w.Body.String())
		}
	})
	t.Run("no forge identity", func(t *testing.T) {
		s, _, _ := newActionTestServer(t)
		w := uploadAttachmentAs(t, s, "alice", "demo", "a.txt", "text/plain", []byte("hi"))
		if w.Code != http.StatusConflict {
			t.Fatalf("status %d, want 409 — body=%s", w.Code, w.Body.String())
		}
		var e apiv1.Error
		decode(t, w, &e)
		if e.Code == nil || *e.Code != codeForgeNotConnected {
			t.Errorf("code = %v, want %q", e.Code, codeForgeNotConnected)
		}
	})
	t.Run("login not allowed", func(t *testing.T) {
		s, _, _ := newActionTestServer(t)
		connectForge(t, s, "alice", "mallory")
		w := uploadAttachmentAs(t, s, "alice", "demo", "a.txt", "text/plain", []byte("hi"))
		if w.Code != http.StatusForbidden {
			t.Fatalf("status %d, want 403 — body=%s", w.Code, w.Body.String())
		}
	})
	t.Run("unknown loop", func(t *testing.T) {
		s, _, _ := newActionTestServer(t)
		connectForge(t, s, "alice", "alice")
		w := uploadAttachmentAs(t, s, "alice", "ghost", "a.txt", "text/plain", []byte("hi"))
		if w.Code != http.StatusNotFound {
			t.Fatalf("status %d, want 404 — body=%s", w.Code, w.Body.String())
		}
	})
}

// serveGet issues an unauthenticated GET against the public serving route.
func serveGet(t *testing.T, s *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

// urlPath strips the absolute base off an attachment URL, leaving the
// /attachments/... path the daemon actually serves.
func urlPath(t *testing.T, u string) string {
	t.Helper()
	i := strings.Index(u, "/attachments/")
	if i < 0 {
		t.Fatalf("url %q has no /attachments/ segment", u)
	}
	return u[i:]
}

func TestServeAttachmentInlineImage(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	data := []byte("fake png")
	w := uploadAttachmentAs(t, s, "alice", "demo", "pic.png", "image/png", data)
	var up attachmentUploadResponse
	decode(t, w, &up)

	g := serveGet(t, s, urlPath(t, up.URL))
	if g.Code != http.StatusOK {
		t.Fatalf("serve status %d — body=%s", g.Code, g.Body.String())
	}
	if ct := g.Header().Get("Content-Type"); ct != "image/png" {
		t.Errorf("Content-Type = %q, want image/png", ct)
	}
	if g.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("missing nosniff header")
	}
	if cd := g.Header().Get("Content-Disposition"); cd != "" {
		t.Errorf("image served with Content-Disposition %q, want inline (none)", cd)
	}
	if !bytes.Equal(g.Body.Bytes(), data) {
		t.Errorf("served bytes differ from upload")
	}
}

func TestServeAttachmentForcesDownloadForNonImage(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	// An .svg/.html would render script inline; both are off the raster
	// allowlist, so both must be forced to download.
	for _, tc := range []struct{ name, ctype string }{
		{"evil.svg", "image/svg+xml"},
		{"page.html", "text/html"},
	} {
		w := uploadAttachmentAs(t, s, "alice", "demo", tc.name, tc.ctype, []byte("<svg/>"))
		var up attachmentUploadResponse
		decode(t, w, &up)
		g := serveGet(t, s, urlPath(t, up.URL))
		if g.Code != http.StatusOK {
			t.Fatalf("%s: serve status %d — body=%s", tc.name, g.Code, g.Body.String())
		}
		if ct := g.Header().Get("Content-Type"); ct != "application/octet-stream" {
			t.Errorf("%s: Content-Type = %q, want application/octet-stream", tc.name, ct)
		}
		if g.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: missing nosniff header", tc.name)
		}
		if cd := g.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment;") {
			t.Errorf("%s: Content-Disposition = %q, want attachment", tc.name, cd)
		}
	}
}

func TestServeAttachmentRejectsBadPaths(t *testing.T) {
	s, _ := newTestServer(t)
	// A hash that is not a 64-char hex string can never address a stored file.
	if g := serveGet(t, s, "/attachments/not-a-hash/x.png"); g.Code != http.StatusNotFound {
		t.Errorf("bad hash status %d, want 404", g.Code)
	}
	// A well-formed hash pointing at a missing file is a 404, not a 500.
	good := strings.Repeat("a", 64)
	if g := serveGet(t, s, "/attachments/"+good+"/missing.png"); g.Code != http.StatusNotFound {
		t.Errorf("missing file status %d, want 404", g.Code)
	}
}

func TestAttachmentSafeName(t *testing.T) {
	cases := map[string]string{
		"screenshot.png":     "screenshot.png",
		"../../etc/passwd":   "passwd",
		"a/b/c.txt":          "c.txt",
		"weird name!@#.png":  "weird_name___.png",
		"":                   "file",
		"...":                "file",
		"good-file_1.2.jpeg": "good-file_1.2.jpeg",
	}
	for in, want := range cases {
		if got := attachmentSafeName(in); got != want {
			t.Errorf("attachmentSafeName(%q) = %q, want %q", in, got, want)
		}
	}
}
