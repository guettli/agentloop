package webui

import (
	"encoding/json"
	"net/http"

	"gopkg.in/yaml.v3"

	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// rawSpecAsMap parses the embedded spec into a generic map so it can be
// re-serialised as either JSON or YAML. oapi-codegen embeds the spec as JSON
// regardless of the source format, so we have to convert back to YAML on the
// fly to publish the original `application/yaml` representation.
func rawSpecAsMap() (map[string]any, error) {
	b, err := apiv1.RawSpec()
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		// Fall back to YAML decoding in case oapi-codegen ever switches the
		// embed format — the API of the docs handler is the same either way.
		if yerr := yaml.Unmarshal(b, &doc); yerr != nil {
			return nil, err
		}
	}
	return doc, nil
}

// apiDocsHTML is the Swagger-UI viewer the server returns from `/api/v1/docs`.
// The bundle is loaded from a public CDN at request time; the spec it renders
// is served from the same origin via `/api/v1/openapi.json`, so the page works
// without any cross-origin configuration.
//
// The page is intentionally minimal — issue #258 just asks for "interactive
// docs"; richer styling can layer on top without changing this handler.
const apiDocsHTML = `<!doctype html>
<html lang="en">
  <head>
    <meta charset="utf-8" />
    <title>AgentLoop Web UI v1 API</title>
    <meta name="viewport" content="width=device-width, initial-scale=1" />
    <link rel="stylesheet" href="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5/swagger-ui.css" />
  </head>
  <body>
    <div id="swagger-ui"></div>
    <script src="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5/swagger-ui-bundle.js" crossorigin></script>
    <script>
      window.addEventListener('load', function () {
        window.ui = SwaggerUIBundle({
          url: '/api/v1/openapi.json',
          dom_id: '#swagger-ui',
          deepLinking: true,
        });
      });
    </script>
  </body>
</html>
`

// handleOpenAPIYAML publishes the embedded spec as YAML. The wire format here
// matches the source `api/openapi.yaml` so downstream codegen tools can consume
// it verbatim.
func (s *Server) handleOpenAPIYAML(w http.ResponseWriter, _ *http.Request) {
	doc, err := rawSpecAsMap()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	b, err := yaml.Marshal(doc)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/yaml")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}

// handleOpenAPIJSON publishes the embedded spec as JSON. Swagger UI loads this
// representation; clients that prefer YAML hit the sibling endpoint.
func (s *Server) handleOpenAPIJSON(w http.ResponseWriter, _ *http.Request) {
	doc, err := rawSpecAsMap()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(doc)
}

// handleAPIDocs serves the Swagger UI viewer wired to /api/v1/openapi.json.
func (s *Server) handleAPIDocs(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(apiDocsHTML))
}
