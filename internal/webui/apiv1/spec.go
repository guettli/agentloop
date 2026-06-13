package apiv1

// RawSpec returns the embedded OpenAPI specification as JSON bytes —
// oapi-codegen embeds the source-of-truth `api/openapi.yaml` as gzipped
// JSON regardless of the input format. The Web UI server converts these
// bytes back to YAML for `/api/v1/openapi.yaml` and re-serialises them as
// JSON for `/api/v1/openapi.json` so external consumers can generate their
// own clients against the same contract the server enforces.
func RawSpec() ([]byte, error) { return rawSpec() }
