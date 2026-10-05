package webui

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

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
	dir := agent.ClaudeStagedSetupTokenDir(s.claudeAuth.home)
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		slog.Error("could not list the staged setup-token captures", "component", "webui",
			"subsystem", "claude-auth", "dir", dir, "reason", redact(err.Error()))
		writeJSONError(w, http.StatusInternalServerError, "could not list the staged captures")
		return
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && captureNameRE.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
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
	raw, err := os.ReadFile(filepath.Join(agent.ClaudeStagedSetupTokenDir(s.claudeAuth.home), name))
	if err != nil {
		if os.IsNotExist(err) {
			writeJSONError(w, http.StatusNotFound, "no such capture")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "could not read that capture")
		return
	}
	// Logged so that handing out a credential is never silent.
	slog.Warn("served a staged setup-token capture to an operator", "component", "webui",
		"subsystem", "claude-auth", "capture", name, "bytes", len(raw))
	writeText(w, refusedScreenSidecar(string(raw)))
}

// writeText serves plain text, so a browser shows it instead of downloading it.
func writeText(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write([]byte(body))
}
