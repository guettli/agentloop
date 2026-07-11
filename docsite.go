package main

import (
	"embed"
	"log/slog"
	"net/http"

	"github.com/guettli/agentloop/internal/docsite"
)

// docsContent embeds the markdown documentation served at /docs. The pages
// under docs/ are the README split into focused topics. Deployment specifics
// (Kubernetes manifests, RBAC, worker Job templates) are deliberately kept
// out of the UI-served docs and live only in the repository (see
// KUBERNETES.md) so the Web UI stays neutral about how the daemon is deployed
// — the Web UI's audience is people filing issues and wiring repos, not
// operators (issue #753). Because this content is compiled into the binary,
// editing any of these files must rebuild the image to take effect — see
// .github/workflows/version-bump.yml, which treats docs/ as code rather than
// a docs-only push that skips the rebuild.
//
//go:embed docs/overview.md docs/concepts.md docs/label-state-machine.md docs/running.md docs/features.md docs/web-ui.md docs/otel.md docs/dev-environment.md docs/recommendations.md
var docsContent embed.FS

// docsPages is the ordered navigation for the /docs site. The first entry is
// also served at /docs/ itself. Slugs are the URL segments under /docs/.
var docsPages = []docsite.Page{
	{Slug: "overview", Title: "Overview", File: "docs/overview.md"},
	{Slug: "concepts", Title: "Concepts", File: "docs/concepts.md"},
	{Slug: "label-state-machine", Title: "Label state machine", File: "docs/label-state-machine.md"},
	{Slug: "running", Title: "Running", File: "docs/running.md"},
	{Slug: "features", Title: "Features", File: "docs/features.md"},
	{Slug: "web-ui", Title: "Web UI", File: "docs/web-ui.md"},
	{Slug: "otel", Title: "Observability", File: "docs/otel.md"},
	{Slug: "dev-environment", Title: "Dev environment", File: "docs/dev-environment.md"},
	{Slug: "recommendations", Title: "Recommendations", File: "docs/recommendations.md"},
}

// resolveDocs renders the embedded documentation into the /docs handler. The
// content is embedded at compile time, so a failure here means the manifest and
// the embedded files drifted — a build bug, caught by TestResolveDocs. Rather
// than refuse to start the whole daemon over a docs glitch, log it and leave
// /docs unrouted (the core loop keeps running); the SPA catch-all does not own
// /docs, so it simply 404s.
func resolveDocs(role string) http.Handler {
	site, err := docsite.New(docsContent, docsPages)
	if err != nil {
		slog.Error("documentation site unavailable at /docs", "component", role, "err", err)
		return nil
	}
	return site
}
