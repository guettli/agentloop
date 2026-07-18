package webui

import (
	"log/slog"
	"net/http"
	"path/filepath"

	"github.com/guettli/agentloop/internal/buildinfo"
	"github.com/guettli/agentloop/internal/installhist"
	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// GetChangelog powers the /changelog SPA page: the git log baked into the
// image at build time plus the append-only install history the daemon
// persists on the repo-data PVC. See issue #864.
func (h *apiHandler) GetChangelog(w http.ResponseWriter, _ *http.Request) {
	entries := buildinfo.Changelog()
	commits := make([]apiv1.ChangelogCommit, 0, len(entries))
	for _, e := range entries {
		c := apiv1.ChangelogCommit{
			Sha:     e.SHA,
			Subject: e.Subject,
			Body:    e.Body,
			Author:  e.Author,
			Date:    e.Date,
		}
		if e.PR > 0 {
			pr := int32(e.PR)
			c.Pr = &pr
		}
		commits = append(commits, c)
	}

	installs := []apiv1.InstallEntry{}
	if dir := h.s.cfg.Data.DataDir; dir != "" {
		hist, err := installhist.Load(filepath.Join(dir, installhist.Filename))
		if err != nil {
			slog.Warn("webui: install history load failed", "component", "webui", "err", err)
		}
		for _, e := range hist {
			ie := apiv1.InstallEntry{
				Commit:      e.Commit,
				FirstSeenAt: e.FirstSeenAt,
			}
			if e.Version != "" {
				v := e.Version
				ie.Version = &v
			}
			if e.Host != "" {
				host := e.Host
				ie.Host = &host
			}
			installs = append(installs, ie)
		}
	}

	info := buildinfo.Get()
	current := apiv1.BuildInfoView{
		Version: info.Version,
		Commit:  info.Commit,
	}
	if info.CommitShort != "" {
		cs := info.CommitShort
		current.CommitShort = &cs
	}
	if info.Date != "" {
		d := info.Date
		current.Date = &d
	}

	writeJSON(w, http.StatusOK, apiv1.ChangelogView{
		Commits:  commits,
		Installs: installs,
		Current:  current,
		RepoURL:  buildinfo.RepoURL,
	})
}
