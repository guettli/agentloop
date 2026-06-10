## Goal

Make `loop/REPO-NAME/config.yaml` autocomplete and validate in editors, with the schema kept in lock-step with the Go loader so the two cannot drift.

## Approach: JSON Schema generated from Go

JSON Schema is the right fit: it is what the standard YAML language server (`yaml-language-server`, used by VS Code's Red Hat YAML extension, Neovim, Helix, Zed, IntelliJ) consumes for completion, hover docs, and inline validation. CUE / TypeSpec / a hand-written XSD are all more powerful but require operators to install extra tooling — JSON Schema is zero-install for the user.

**Single source of truth = the Go `configYAML` struct** in `internal/config/config.go:106`. The schema is generated from it, not maintained alongside it. This is the cheapest way to guarantee "schema and code are aligned" (issue requirement).

**Do not rename `config.yaml`.** The two wiring mechanisms below (schema header comment + filename glob) both work with the current name, and a rename would churn every existing operator's deployment repo.

## Concrete steps

1. **Add a schema generator** (`internal/config/schemagen/main.go`, behind `//go:build ignore`):
   - Use `github.com/invopop/jsonschema` (mature, struct-tag driven, no CGO).
   - Reflect over `configYAML` to produce `api/config.schema.json`.
   - Pull `description` / `default` / `examples` from struct-tag additions (see step 2).
   - Wired via `//go:generate go run ./internal/config/schemagen` so it joins the existing `go generate ./...` in `Taskfile.yaml:24`.

2. **Enrich `configYAML` struct tags** in `internal/config/config.go:106` so the generated schema has hover docs:
   - Add `jsonschema:"description=...,default=..."` (or use `jsonschema_description` / `jsonschema_extras` per the library's convention) on each field. The descriptions already exist as Go doc comments on the `Config` struct — copy them verbatim into the tags.
   - Mark `repoURL` and `usernames` as required.
   - Constrain `headBranch` / duration fields with `pattern` (Go-duration regex) so the language server flags typos like `30mim`.
   - Mark `webhookSecret` / `webhookSecretEnv` as mutually exclusive via `oneOf` (one of: neither set, only `webhookSecret`, only `webhookSecretEnv`).
   - Set `additionalProperties: false` at the root so unknown keys are flagged in the editor the same way `yaml.KnownFields(true)` flags them at load time (`internal/config/config.go:132`).

3. **Wire the schema into user files** so autocomplete works without any editor config:
   - Prepend `# yaml-language-server: $schema=https://raw.githubusercontent.com/guettli/agentloop/main/api/config.schema.json` to:
     - the scaffold output in `init.go:84` (`configYAML` function)
     - `example/loop/agentloop/config.yaml:1`
   - Document the same header in the README config.yaml section (`README.md:38`) so operators with pre-existing loops can opt in by adding one line.

4. **Keep schema in lock-step with the code** by extending the existing `generate-check` task in `Taskfile.yaml:33`:
   - After `task generate`, fail if `git diff --quiet -- api/config.schema.json` reports drift.
   - This is the same pattern already used for the OpenAPI generated files, so CI behavior is consistent.

5. **Round-trip test** in `internal/config/config_test.go`:
   - New `TestExampleConfigMatchesSchema`: load `api/config.schema.json`, validate `example/loop/agentloop/config.yaml` against it with `github.com/santhosh-tekuri/jsonschema/v6` (pure-Go, no CGO).
   - New `TestSchemaCoversAllFields`: reflect over `configYAML`, assert every YAML-tagged field appears as a property in the generated schema. Cheap safety net against someone adding a Go field without re-running `task generate`.

6. **Docs:**
   - Add a short "Editor autocomplete" subsection under the `config.yaml` block in `README.md:38` explaining the header line, that the schema is auto-loaded by the Red Hat YAML extension / `yaml-language-server`, and that operators on private mirrors can also point `yaml.schemas` at a vendored copy.
   - No new top-level doc file.

## Alternatives considered (and rejected)

- **Hand-write the JSON Schema.** Rejected: the issue explicitly asks the two to stay aligned, and any hand-maintained second source of truth will drift the moment someone adds a field.
- **Generate Go from the schema** (reverse direction). Rejected: the Go struct also encodes validation logic (`validate()` in `internal/config/config.go:203`) and per-field parsing rules (duration strings, env-var resolution); JSON Schema can't express those, so Go has to stay primary.
- **CUE.** More expressive but every operator would need a CUE LSP installed. JSON Schema is the lingua franca for YAML editors today.
- **Rename `config.yaml`** (e.g. to `agentloop.yaml`). Rejected — provides no autocomplete benefit (the `$schema` header works regardless of filename), and would force every existing operator to migrate.

## Out of scope

- Schema generation for `acpx-config` and `prompts/*.md` front-matter. The issue is specifically about `config.yaml`; if the approach lands well, the same generator pattern can later be applied to `Prompt` (`internal/config/prompt.go`) and to acpx, but bundling them now expands the blast radius unnecessarily.
