package config

import (
	"encoding/json"
	"reflect"
)

// SchemaURL is the canonical location of the generated JSON Schema for
// config.yaml. Editors with yaml-language-server (VS Code's Red Hat YAML
// extension, Neovim, Helix, IntelliJ, Zed) auto-load this URL when a
// config.yaml carries the matching `# yaml-language-server: $schema=...`
// header, providing autocomplete and inline validation.
const SchemaURL = "https://raw.githubusercontent.com/guettli/agentloop/main/api/config.schema.json"

// SchemaHeader is the one-line YAML comment scaffolded into every new
// config.yaml so yaml-language-server picks up SchemaURL without any
// editor-side configuration.
const SchemaHeader = "# yaml-language-server: $schema=" + SchemaURL

// goDurationPattern is a permissive regex that matches the strings
// time.ParseDuration accepts (e.g. "1h", "30m", "2h45m", "500ms"). The
// language server uses it to flag typos like "30mim" while still accepting
// every valid combination.
const goDurationPattern = `^-?(\d+(\.\d+)?(ns|us|µs|ms|s|m|h))+$`

// BuildSchema returns the JSON Schema (draft 2020-12) describing the
// on-disk shape of config.yaml. The schema is generated from this single
// in-code source of truth: the schemagen tool marshals it to
// api/config.schema.json, and TestSchemaCoversAllYAMLFields verifies it
// stays in sync with configYAML's yaml tags so the two cannot drift.
func BuildSchema() map[string]any {
	return map[string]any{
		"$schema":     "https://json-schema.org/draft/2020-12/schema",
		"$id":         SchemaURL,
		"title":       "agentloop loop config",
		"description": "Schema for loop/REPO-NAME/config.yaml. See https://github.com/guettli/agentloop#configyaml.",
		"type":        "object",
		"required":    []string{"repoURL", "usernames"},
		// additionalProperties:false mirrors yaml.Decoder.KnownFields(true)
		// in Load: unknown keys are an error at load time, so the editor
		// should flag them too.
		"additionalProperties": false,
		// webhookSecret and webhookSecretEnv are mutually exclusive (see
		// Load). "not allOf required" disallows both being set without
		// requiring either, matching the loader's behaviour.
		"not": map[string]any{
			"required": []string{"webhookSecret", "webhookSecretEnv"},
		},
		"properties": map[string]any{
			"repoURL": map[string]any{
				"type":        "string",
				"description": "Repository URL, e.g. https://github.com/guettli/agentloop.",
				"format":      "uri",
				"examples":    []string{"https://github.com/guettli/agentloop"},
			},
			"usernames": map[string]any{
				"type":        "array",
				"description": "Allowlist of issue authors. Only issues created by one of these users are processed. Required and non-empty: otherwise anyone could instruct agents by creating an issue.",
				"minItems":    1,
				"items": map[string]any{
					"type":      "string",
					"minLength": 1,
				},
			},
			"botUsernames": map[string]any{
				"type":        "array",
				"description": "Optional second allowlist for trusted forge automation accounts (e.g. \"forgejo-actions\", \"github-actions[bot]\", \"gitea-actions\") that may task the loop the same way a human in usernames does. Must not overlap with usernames.",
				"items": map[string]any{
					"type":      "string",
					"minLength": 1,
				},
				"examples": []any{
					[]string{"forgejo-actions", "github-actions[bot]", "gitea-actions"},
				},
			},
			"botUsername": map[string]any{
				"type":        "string",
				"description": "Forge login the loop's own PAT authenticates as. When set, the loop watches issue and PR comments for \"@<botUsername>\" mentions and either answers (allowlisted asker) or posts a refusal (non-allowlisted asker). Empty disables the mention-answer feature.",
			},
			"exclusionLabels": map[string]any{
				"type":        "array",
				"description": "Globally excludes issues carrying any of these labels, for example \"NeedSupervisor\".",
				"items":       map[string]any{"type": "string"},
			},
			"headBranch": map[string]any{
				"type":        "string",
				"description": "Branch clones are reset to. Defaults to \"main\".",
				"default":     "main",
			},
			"rateLimitWindow": map[string]any{
				"type":        "string",
				"description": "Per-issue rate-limit window as a Go duration string (e.g. \"1h\", \"30m\"). Defaults to 1h.",
				"pattern":     goDurationPattern,
				"default":     "1h",
				"examples":    []string{"1h", "30m", "2h"},
			},
			"rateLimitMax": map[string]any{
				"type":        "integer",
				"description": "Per-issue rate-limit ceiling (max agent starts within rateLimitWindow). Defaults to 10.",
				"minimum":     1,
				"default":     10,
			},
			"defaultPrompts": map[string]any{
				"type":        "boolean",
				"description": "Toggle whether the built-in plan/code prompts are merged into the loop when not overridden by a user file. Defaults to true. Set to false to require all prompts to come from prompts/*.md.",
				"default":     true,
			},
			"supervisorNotifyURLs": map[string]any{
				"type":        "array",
				"description": "List of shoutrrr URLs (https://containrrr.dev/shoutrrr/) fanned a notification whenever an issue is observed carrying the NeedSupervisor label for the first time. Empty disables notifications.",
				"items": map[string]any{
					"type":      "string",
					"minLength": 1,
				},
				"examples": []any{
					[]string{
						"smtp://user:pass@smtp.example.com:587/?from=alerts@example.com&to=foo@example.com",
						"telegram://<bot-token>@telegram?chats=@fooUser",
					},
				},
			},
			"idleAlertWindow": map[string]any{
				"type":        "string",
				"description": "\"Pushme\" idle warning window as a Go duration string. When no agent has been started across this loop for at least this long, a brief notification fans out through supervisorNotifyURLs. Defaults to 6h. Set to 0 to disable.",
				"pattern":     goDurationPattern,
				"default":     "6h",
				"examples":    []string{"6h", "30m", "0s"},
			},
			"stuckAlertWindow": map[string]any{
				"type":        "string",
				"description": "Stuck-loop warning window as a Go duration string. When input issues are visible but no agent starts and no counter (skipped, waiting, rateLimited, cooldown) explains the zero for at least this long, a brief notification fans out through supervisorNotifyURLs. Distinct from idleAlertWindow because it fires only on unexplained zero-starts. Defaults to 30m. Set to 0 to disable.",
				"pattern":     goDurationPattern,
				"default":     "30m",
				"examples":    []string{"30m", "10m", "0s"},
			},
			"webhookSecret": map[string]any{
				"type":        "string",
				"description": "Inline secret used to authenticate POST /webhooks/<loop> on the daemon's Web UI. Mutually exclusive with webhookSecretEnv. Must be at least 16 characters.",
				"minLength":   16,
			},
			"webhookSecretEnv": map[string]any{
				"type":        "string",
				"description": "Name of the env var holding the webhook secret (resolved at load time). Mutually exclusive with webhookSecret.",
				"minLength":   1,
				"examples":    []string{"AGENTLOOP_AGENTLOOP_HOOK_SECRET"},
			},
			"workerImage": map[string]any{
				"type":        "string",
				"description": "Container image for the per-issue worker. Empty means use the cluster-wide default image. When devcontainer is true, this becomes the envbuilder fallback image. Ignored by dispatchers that do not use per-worker container images.",
				"examples":    []string{"ghcr.io/guettli/agentloop-dev:latest"},
			},
			"devcontainer": map[string]any{
				"type":        "boolean",
				"description": "Build the per-issue worker from the repo's .devcontainer/devcontainer.json via coder/envbuilder instead of running workerImage directly. Only honored by dispatchers that build worker images. Defaults to false.",
				"default":     false,
			},
			"chat": map[string]any{
				"type":                 "object",
				"description":          "Per-issue chat feature: a live acpx-backed conversation attached to a forge issue. Omitted or with enabled:false the feature stays off; when enabled, the daemon dispatches a short-lived worker Pod per chat that resumes its acpx session transparently across idle-teardowns.",
				"additionalProperties": false,
				"properties": map[string]any{
					"enabled": map[string]any{
						"type":        "boolean",
						"description": "Opt-in switch. Chat endpoints and UI stay hidden for this loop until enabled is true.",
						"default":     false,
					},
					"idleTimeout": map[string]any{
						"type":        "string",
						"description": "Silence window before the worker sends SIGTERM to acpx and exits. A subsequent user message re-dispatches a fresh worker Pod that resumes the acpx session. Defaults to 10m. Must be > 0.",
						"pattern":     goDurationPattern,
						"default":     "10m",
						"examples":    []string{"10m", "5m", "30m"},
					},
					"maxRunSeconds": map[string]any{
						"type":        "integer",
						"description": "Hard ceiling (Job activeDeadlineSeconds) above idleTimeout so a wedged worker cannot outlive the cluster's patience. Must exceed idleTimeout in seconds. Defaults to 900 (15 minutes).",
						"minimum":     1,
						"default":     900,
					},
					"maxConcurrent": map[string]any{
						"type":        "integer",
						"description": "Cap on the number of live chat worker Pods this loop may hold at once. Defaults to 4.",
						"minimum":     1,
						"default":     4,
					},
					"canUpdateIssue": map[string]any{
						"type":        "boolean",
						"description": "When true, the chat agent may comment on / label / close the attached issue (full forge tool set). When false (default), the agent may only reply into the chat.",
						"default":     false,
					},
				},
			},
		},
	}
}

// MarshalSchema renders BuildSchema as deterministic, indented JSON ready
// to write to api/config.schema.json. The trailing newline matches the
// gofmt-style convention used by the existing generated artifacts.
func MarshalSchema() ([]byte, error) {
	b, err := json.MarshalIndent(BuildSchema(), "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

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
