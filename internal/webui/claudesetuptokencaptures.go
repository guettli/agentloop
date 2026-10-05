package webui

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"

	"github.com/guettli/agentloop/internal/agent"
)

// Reading a staged capture back, from wherever the operator is.
//
// When a mint fails, the pty bytes are kept (claudesetuptokenmint.go) so the
// credential the operator just consented to is not destroyed. That is worth
// nothing if nobody can read them: the files sit on the leader's data volume,
// and recovering the 2026-10-05 capture took root SSH to the node and a
// hand-written script — which an operator on a phone does not have. The safety
// net has to be reachable by the person it is for.
//
// So the capture is served RENDERED, as plain text, to an authenticated
// operator: the same screen replay that reads a token during a mint, applied to
// the stored bytes. Plain text rather than JSON because the point is that a
// browser on a phone can show it, and the operator then pastes the token into
// the Long-lived token card, which verifies it against the API before storing.
//
// Yes, this endpoint can return a credential. That is its purpose, and the
// alternative — a credential nobody can reach — is what the incident cost.
// It is gated exactly like every other setup-token entry point.

// captureNameRE is what stagedPath writes: "capture-<stamp>.pty", optionally
// with a collision counter. Anchored, and the only characters allowed are the
// ones that name can contain, so no request can walk out of the directory.
var captureNameRE = regexp.MustCompile(`^capture-[0-9A-Za-z]+(-[0-9]+)?\.pty$`)

// handleClaudeSetupTokenCaptures (GET /api/v1/claude-auth/setup-token/captures)
// lists the staged captures, newest first, as plain text.
func (s *Server) handleClaudeSetupTokenCaptures(w http.ResponseWriter, r *http.Request) {
	if !s.setupTokenEntryAllowed(w, r) {
		return
	}
	dir, ok := s.capturesDir(w)
	if !ok {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		slog.Error("could not list the staged setup-token captures", "component", "webui",
			"subsystem", "claude-auth", "dir", dir, "reason", redact(err.Error()))
		writeJSONError(w, http.StatusInternalServerError, "could not list the staged captures")
		return
	}
	var names []string
	for _, e := range entries {
		if !captureNameRE.MatchString(e.Name()) {
			continue
		}
		// Regular files only: a symlink is not a capture, and os.Stat below
		// would otherwise report its target's size.
		if !e.Type().IsRegular() {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))

	var b strings.Builder
	if len(names) == 0 {
		b.WriteString("No staged captures. A capture is written only when a mint fails.\n")
	}
	for _, name := range names {
		line := name
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil {
			line = fmt.Sprintf("%s\t%d bytes\t%s", name, info.Size(), info.ModTime().UTC().Format("2006-01-02 15:04:05Z"))
		}
		b.WriteString(line + "\n")
		b.WriteString("  " + r.URL.Path + "/" + name + "\n")
	}
	writeText(w, b.String())
}

// handleClaudeSetupTokenCapture (GET /api/v1/claude-auth/setup-token/captures/{name})
// returns one capture as the screen the CLI drew.
func (s *Server) handleClaudeSetupTokenCapture(w http.ResponseWriter, r *http.Request) {
	if !s.setupTokenEntryAllowed(w, r) {
		return
	}
	name := r.PathValue("name")
	if !captureNameRE.MatchString(name) {
		slog.Warn("rejected a staged-capture request with an unusable name", "component", "webui",
			"subsystem", "claude-auth", "name_len", len(name))
		writeJSONError(w, http.StatusBadRequest, "not a capture name")
		return
	}
	dir, ok := s.capturesDir(w)
	if !ok {
		return
	}
	raw, err := readCaptureFile(filepath.Join(dir, name))
	if err != nil {
		if os.IsNotExist(err) {
			writeJSONError(w, http.StatusNotFound, "no such capture")
			return
		}
		slog.Error("could not read a staged capture", "component", "webui", "subsystem", "claude-auth",
			"capture", name, "reason", redact(err.Error()))
		var rejected captureRejected
		if errors.As(err, &rejected) {
			writeJSONError(w, http.StatusBadRequest, rejected.Error())
			return
		}
		// Not echoed: a PathError carries the leader's absolute path.
		writeJSONError(w, http.StatusInternalServerError, "could not read that capture")
		return
	}
	// Logged so that handing out a credential is never silent.
	slog.Warn("served a staged setup-token capture to an operator", "component", "webui",
		"subsystem", "claude-auth", "capture", name, "bytes", len(raw))
	rendered := refusedScreenSidecar(string(raw))
	if rendered == "" {
		writeText(w, "That capture renders to an empty screen: "+
			fmt.Sprintf("%d bytes of terminal output that drew nothing.\n", len(raw)))
		return
	}
	writeText(w, rendered)
}

// capturesDir is the staging directory, or false having answered the request.
//
// An unset HOME must FAIL here. ClaudeStagedSetupTokenDir("") is a relative
// path, so the listing would read the daemon's working directory and answer "No
// staged captures" — a safety-net endpoint reporting a false all-clear, which is
// the shape of failure that cost three credentials. Every sibling entry point
// guards it; so does this one.
func (s *Server) capturesDir(w http.ResponseWriter) (string, bool) {
	if s.claudeAuth.home == "" {
		slog.Error("cannot serve staged captures: HOME is not set", "component", "webui", "subsystem", "claude-auth")
		writeJSONError(w, http.StatusInternalServerError,
			"HOME is not set; cannot locate the staged captures")
		return "", false
	}
	return agent.ClaudeStagedSetupTokenDir(s.claudeAuth.home), true
}

// maxServedCaptureBytes bounds what will be rendered for a request. A capture of
// the real flow is a few kilobytes; rendering is quadratic-ish in newlines
// (every scroll allocates a row), so a hand-planted megabyte would cost seconds
// of CPU and gigabytes of churn per request.
const maxServedCaptureBytes = 1 << 20

// captureRejected is a reason the operator should be shown: it describes the
// file, not the filesystem. Anything else -- a PathError carrying the leader's
// absolute path, a permission problem -- is logged and answered generically.
type captureRejected struct{ msg string }

func (e captureRejected) Error() string { return e.msg }

// readCaptureFile reads a capture without following a symlink and without
// trusting its size. The anchored name pattern is the only other boundary on
// this directory, and a symlink planted there would otherwise be served
// rendered — it needs write access as the daemon user, so this is depth, not
// the last line.
func readCaptureFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, captureRejected{fmt.Sprintf("%s is not a regular file", filepath.Base(path))}
	}
	if info.Size() > maxServedCaptureBytes {
		return nil, captureRejected{fmt.Sprintf(
			"that capture is %d bytes, over the %d-byte limit this endpoint renders",
			info.Size(), maxServedCaptureBytes)}
	}
	return io.ReadAll(io.LimitReader(f, maxServedCaptureBytes))
}

// writeText serves plain text, so a browser shows it instead of downloading it.
func writeText(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write([]byte(body))
}
