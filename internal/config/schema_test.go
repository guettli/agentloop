package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// schemaYAMLFields returns every yaml tag declared on configYAML. It is
// used by the test that proves the schema covers every loader field.
func schemaYAMLFields() []string {
	t := reflect.TypeOf(configYAML{})
	out := make([]string, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		tag := t.Field(i).Tag.Get("yaml")
		if tag == "" || tag == "-" {
			continue
		}
		out = append(out, tag)
	}
	return out
}

// TestSchemaCoversAllYAMLFields proves the in-code schema in BuildSchema
// covers every field the loader knows about. If someone adds a field to
// configYAML without updating BuildSchema, this fails — the editor would
// otherwise flag the new key as unknown (additionalProperties:false) even
// though the loader accepts it.
func TestSchemaCoversAllYAMLFields(t *testing.T) {
	schema := BuildSchema()
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("BuildSchema().properties: not a map[string]any")
	}

	var missing []string
	for _, tag := range schemaYAMLFields() {
		// webhookSecretEnv is yaml-only — it has no Config field but does
		// have a schema entry. Both yaml tags must be in the schema.
		if _, ok := props[tag]; !ok {
			missing = append(missing, tag)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		t.Fatalf("schema is missing properties for configYAML fields: %v", missing)
	}
}

// TestSchemaHasNoOrphanProperties is the inverse check: every schema
// property must correspond to a yaml tag on configYAML, so the schema
// cannot grow keys the loader will reject as unknown fields.
func TestSchemaHasNoOrphanProperties(t *testing.T) {
	known := map[string]bool{}
	for _, tag := range schemaYAMLFields() {
		known[tag] = true
	}
	props := BuildSchema()["properties"].(map[string]any)
	var orphans []string
	for name := range props {
		if !known[name] {
			orphans = append(orphans, name)
		}
	}
	if len(orphans) > 0 {
		sort.Strings(orphans)
		t.Fatalf("schema has properties not on configYAML: %v", orphans)
	}
}

// TestSchemaJSONIsUpToDate fails if api/config.schema.json has drifted from
// BuildSchema. Reproduces the generate-check pattern used by the OpenAPI
// pipeline: a developer who edits the in-code schema without running
// `task generate` fails CI here instead of shipping a stale JSON file.
func TestSchemaJSONIsUpToDate(t *testing.T) {
	want, err := MarshalSchema()
	if err != nil {
		t.Fatalf("MarshalSchema: %v", err)
	}
	path := filepath.Join("..", "..", "api", "config.schema.json")
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(got) != string(want) {
		t.Fatalf("api/config.schema.json is stale; run `task generate` (or `go generate ./internal/config/`)")
	}
}

// TestSchemaIsValidJSON guards against typos in BuildSchema that would
// make the generated file unparseable by yaml-language-server.
func TestSchemaIsValidJSON(t *testing.T) {
	b, err := MarshalSchema()
	if err != nil {
		t.Fatalf("MarshalSchema: %v", err)
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("generated schema is not valid JSON: %v", err)
	}
}

// TestExampleConfigCarriesSchemaHeader ensures the example repo ships the
// yaml-language-server header so users copying it get editor autocomplete
// out of the box.
func TestExampleConfigCarriesSchemaHeader(t *testing.T) {
	path := filepath.Join("..", "..", "example", "repo", "agentloop", "config.yaml")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if !strings.HasPrefix(string(b), SchemaHeader) {
		t.Fatalf("example config.yaml must start with the schema header %q; got first line: %q",
			SchemaHeader, firstLine(string(b)))
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
