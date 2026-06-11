// Schemagen writes the JSON Schema describing config.yaml to disk so
// editors with yaml-language-server (VS Code's Red Hat YAML extension,
// Neovim, Helix, IntelliJ, Zed) can provide autocomplete, hover docs and
// inline validation for the loop config.
//
// The single source of truth is config.BuildSchema in
// internal/config/schema.go; this main only marshals it. Run via
// `task generate` (or `go generate ./...`); the generate-check task fails
// CI when the on-disk JSON drifts from the in-code schema.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/guettli/agentloop/internal/config"
)

func main() {
	out := flag.String("o", "api/config.schema.json", "output path for the generated JSON Schema")
	flag.Parse()

	b, err := config.MarshalSchema()
	if err != nil {
		fmt.Fprintf(os.Stderr, "schemagen: marshal: %v\n", err)
		os.Exit(1)
	}
	if err := os.WriteFile(*out, b, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "schemagen: write %s: %v\n", *out, err)
		os.Exit(1)
	}
}
