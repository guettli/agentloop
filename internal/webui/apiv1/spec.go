package apiv1

// RawSpec returns the embedded OpenAPI specification as YAML bytes — the
// exact source-of-truth `api/openapi.yaml` that the code in this package was
// generated from. The Web UI server publishes this at
// `/api/v1/openapi.yaml` (and converts it to JSON for `/api/v1/openapi.json`)
// so external consumers can generate their own clients against the same
// contract the server enforces.
func RawSpec() ([]byte, error) { return rawSpec() }
