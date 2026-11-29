package webui

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/guettli/agentloop/internal/loop"
	"github.com/guettli/agentloop/internal/webui/store"
)

// Attachments (issue #1318) let a user attach files when creating an issue,
// commenting on one, or chatting with a repo. The flow is deliberately thin:
// the browser uploads each picked file to POST
// /api/v1/loops/{loop}/attachments, which stores it content-addressed and
// returns an absolute public URL; the SPA then inserts plain markdown
// (`![name](url)` for images, `[name](url)` otherwise) into the textarea and
// the existing create/comment/chat request posts that text unchanged. All the
// file handling is isolated behind this one upload endpoint plus the public
// GET /attachments/{hash}/{name} serving route — the JSON API pipeline never
// sees a file.

const (
	// maxAttachmentBytes caps a single upload at 5 MB (issue #1318). The cap is
	// enforced while reading via http.MaxBytesReader so an oversized upload is
	// rejected without buffering the whole body.
	maxAttachmentBytes = 5 << 20

	// attachmentsDirName is the shared, cross-loop store directory under the
	// daemon's data dir. Files are content-addressed, so identical bytes from
	// any loop dedup onto the same path.
	attachmentsDirName = "attachments"

	// attachmentFormField is the multipart form field carrying the file.
	attachmentFormField = "file"
)

// attachmentHashRe matches a lower-case hex SHA-256 — the capability token in an
// attachment URL. Validating the shape keeps the serving route from touching
// anything outside the content-addressed store.
var attachmentHashRe = regexp.MustCompile(`^[a-f0-9]{64}$`)

// inlineImageTypes is the tight allowlist of raster image types served inline
// with their real Content-Type. Everything else — including SVG and HTML — is
// forced to download (Content-Disposition: attachment) so an uploaded file can
// never execute script in the daemon's origin (a stored-XSS surface, since the
// store serves arbitrary user files with no auth).
var inlineImageTypes = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
}

// attachmentSafeName strips a client-supplied filename down to a single safe
// path segment: the base name with any character outside a small allowlist
// replaced by "_". An empty or all-stripped name falls back to "file". The
// result never contains a path separator, ".." or leading dot-run, so it is
// safe both as the on-disk name and as the last URL segment.
func attachmentSafeName(name string) string {
	name = filepath.Base(strings.TrimSpace(name))
	// filepath.Base maps "" / "." / "/" to "." — treat those as no name.
	if name == "" || name == "." || name == ".." || name == string(filepath.Separator) {
		return "file"
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.' || r == '-' || r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.TrimLeft(b.String(), ".")
	if out == "" {
		return "file"
	}
	return out
}

// attachmentContentType picks the Content-Type reported for filename, using the
// inline allowlist first and the declared type as a fallback for the upload
// response. Serving relies on the extension, not on any persisted metadata.
func attachmentContentType(filename, declared string) string {
	if ct, ok := inlineImageTypes[strings.ToLower(filepath.Ext(filename))]; ok {
		return ct
	}
	if declared = strings.TrimSpace(declared); declared != "" {
		return declared
	}
	return "application/octet-stream"
}

// attachmentsRoot returns the shared content-addressed store directory.
func (s *Server) attachmentsRoot() string {
	return filepath.Join(s.cfg.Data.DataDir, attachmentsDirName)
}

// attachmentUploadResponse is the JSON body returned by a successful upload. url
// is absolute so it renders in the forge (via GitHub's camo proxy) and can be
// fetched by the worker pod straight from the markdown.
type attachmentUploadResponse struct {
	URL         string `json:"url"`
	Filename    string `json:"filename"`
	ContentType string `json:"contentType"`
	Size        int64  `json:"size"`
}

// handleUploadAttachment stores one uploaded file content-addressed and returns
// its public URL. It is hand-written (registered outside the codegen surface,
// like /api/v1/claude-auth) because it is the only multipart endpoint — the
// generated JSON pipeline does not model file bodies. Auth mirrors
// CreateLoopIssue: an authenticated session whose connected forge login is in
// the loop's usernames allowlist, so the same callers that can open an issue,
// comment or chat can upload attachments for it.
func (s *Server) handleUploadAttachment(w http.ResponseWriter, r *http.Request) {
	loopName := r.PathValue("loop")
	if !s.authorizeAttachmentUpload(w, r, loopName) {
		return
	}

	// Cap the body before parsing so an oversized upload is rejected without
	// buffering it all. MaxBytesReader makes reads past the limit fail, and
	// FormFile reads through it.
	r.Body = http.MaxBytesReader(w, r.Body, maxAttachmentBytes)
	if err := r.ParseMultipartForm(maxAttachmentBytes); err != nil {
		if isMaxBytesError(err) {
			writeJSONError(w, http.StatusRequestEntityTooLarge,
				fmt.Sprintf("attachment exceeds the %d MB limit", maxAttachmentBytes>>20))
			return
		}
		writeJSONError(w, http.StatusBadRequest, "invalid multipart form: "+err.Error())
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()

	file, header, err := r.FormFile(attachmentFormField)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest,
			fmt.Sprintf("no %q file part in the upload", attachmentFormField))
		return
	}
	defer func() { _ = file.Close() }()

	data, err := io.ReadAll(file)
	if err != nil {
		if isMaxBytesError(err) {
			writeJSONError(w, http.StatusRequestEntityTooLarge,
				fmt.Sprintf("attachment exceeds the %d MB limit", maxAttachmentBytes>>20))
			return
		}
		writeJSONError(w, http.StatusBadRequest, "read upload: "+err.Error())
		return
	}
	if len(data) == 0 {
		writeJSONError(w, http.StatusBadRequest, "the uploaded file is empty")
		return
	}

	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	name := attachmentSafeName(header.Filename)

	dir := filepath.Join(s.attachmentsRoot(), hash)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "store attachment: "+err.Error())
		return
	}
	dest := filepath.Join(dir, name)
	// Content-addressed: identical bytes under the same name dedup. Skip the
	// write when the file already exists so re-uploads are cheap.
	if _, statErr := os.Stat(dest); errors.Is(statErr, os.ErrNotExist) {
		if err := os.WriteFile(dest, data, 0o644); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "store attachment: "+err.Error())
			return
		}
	}

	writeJSON(w, http.StatusCreated, attachmentUploadResponse{
		URL:         fmt.Sprintf("%s/attachments/%s/%s", loop.UILinkBaseURL, hash, name),
		Filename:    name,
		ContentType: attachmentContentType(name, header.Header.Get("Content-Type")),
		Size:        int64(len(data)),
	})
}

// authorizeAttachmentUpload enforces the same trust boundary as an issue action
// without building a forge client (no network): the caller must be
// authenticated, the loop must exist, the caller must have a connected forge
// identity, and that identity's forge login must be in the loop's usernames
// allowlist. It writes the appropriate error and returns false on any failure.
func (s *Server) authorizeAttachmentUpload(w http.ResponseWriter, r *http.Request, loopName string) bool {
	p, ok := s.requireScope(w, r, store.TokenScopeAct)
	if !ok {
		return false
	}
	username := p.username
	repo, err := s.cfg.Data.FindRepo(loopName)
	if errors.Is(err, os.ErrNotExist) {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("loop %q not found", loopName))
		return false
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	fi, ok, err := s.cfg.Store.GetForgeIdentity(username)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	if !ok {
		writeJSONErrorCode(w, http.StatusConflict,
			"connect a forge account before uploading attachments", codeForgeNotConnected)
		return false
	}
	if !authorizedLogin(repo.Config, fi.Login) {
		writeJSONError(w, http.StatusForbidden,
			fmt.Sprintf("forge user %q is not in loop %q's usernames allowlist", fi.Login, loopName))
		return false
	}
	return true
}

// handleServeAttachment serves a stored attachment. It is intentionally
// unauthenticated: the SHA-256 in the path is the unguessable capability token,
// and both the forge (rendering the markdown via camo) and the worker pod need
// to fetch it without a session cookie. Security hardening: nosniff on every
// response, and only the raster image allowlist is served inline — everything
// else, including SVG and HTML, is forced to download so an uploaded file can
// never run script in the daemon's origin.
func (s *Server) handleServeAttachment(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	name := r.PathValue("name")
	if !attachmentHashRe.MatchString(hash) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	safe := attachmentSafeName(name)
	// A name that does not survive sanitisation unchanged cannot address a real
	// stored file (they are written under the sanitised name), and letting it
	// through would risk traversal — reject rather than guess.
	if safe != name {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	path := filepath.Join(s.attachmentsRoot(), hash, safe)

	f, err := os.Open(path)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	w.Header().Set("X-Content-Type-Options", "nosniff")
	if ct, ok := inlineImageTypes[strings.ToLower(filepath.Ext(safe))]; ok {
		w.Header().Set("Content-Type", ct)
	} else {
		// Force a download for anything not on the inline allowlist so SVG/HTML
		// cannot render (and execute) in the daemon's origin.
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", safe))
	}
	// ServeContent honours the Content-Type we set (no sniffing) and adds Range
	// / conditional handling; the content hash makes the bytes immutable, so a
	// long-lived immutable cache is safe.
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeContent(w, r, safe, info.ModTime(), f)
}

// isMaxBytesError reports whether err is the *http.MaxBytesError raised when an
// upload exceeds maxAttachmentBytes, so the handler can map it to 413.
func isMaxBytesError(err error) bool {
	var mbe *http.MaxBytesError
	return errors.As(err, &mbe)
}
