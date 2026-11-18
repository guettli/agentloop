package webui

import (
	"net/http"
	"os"
	"path/filepath"
)

// defaultClientsDir is where the container image puts the agentloop client
// binaries (docker/Dockerfile, stage clients).
const defaultClientsDir = "/agentloop/clients"

// clientPlatforms are the os/arch pairs the image builds the client for
// (docker/Dockerfile, stage clients; TestClientPlatformsMatchDockerfile).
var clientPlatforms = map[string]map[string]bool{
	"linux":   {"amd64": true, "arm64": true},
	"darwin":  {"amd64": true, "arm64": true},
	"windows": {"amd64": true, "arm64": true},
}

// handleClientDownload (GET /downloads/agentloop/{os}/{arch}) serves the
// small agentloop client (login, ssh-proxy) for a developer machine, as
// `agentloop` (`agentloop.exe` on Windows), so the ~/.ssh/config block is the
// same as with the full binary. The client matches this daemon's version.
func (s *Server) handleClientDownload(w http.ResponseWriter, r *http.Request) {
	goos, arch := r.PathValue("os"), r.PathValue("arch")
	if !clientPlatforms[goos][arch] {
		writeJSONError(w, http.StatusNotFound, "no agentloop client for "+goos+"/"+arch+"; available: linux, darwin, windows × amd64, arm64")
		return
	}
	ext := ""
	if goos == "windows" {
		ext = ".exe"
	}
	dir := s.cfg.ClientsDir
	if dir == "" {
		dir = defaultClientsDir
	}
	f, err := os.Open(filepath.Join(dir, "agentloop-"+goos+"-"+arch+ext))
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "this daemon has no agentloop client binaries (built without the image's clients stage)")
		return
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="agentloop`+ext+`"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Revalidate: after an upgrade a cache must not hand out the old client.
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, "", fi.ModTime(), f)
}
