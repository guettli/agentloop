## Background

Agentloop itself does not call any LLM API. It shells out to `acpx` (`github.com/openclaw/acpx`), which wraps the underlying agent CLIs — `claude` (Claude Code), `codex` (OpenAI), `gemini`, etc. Which CLI runs is chosen per loop in `acpx-config` (`internal/agent/agent.go:54`, example at `example/loop/agentloop/acpx-config`).

Because the API key reaches the model provider through the agent CLI's own environment variables, switching to OpenRouter is configuration, not a code change in agentloop. OpenRouter exposes Anthropic-compatible (`/api/v1`) and OpenAI-compatible (`/api/v1`) endpoints, so the existing `claude` and `codex` backends can be re-pointed at it via `ANTHROPIC_BASE_URL` / `OPENAI_BASE_URL` env vars. Model selection is already plumbed via `promptArgs: [--model, <slug>]`.

This plan adds documentation and a worked example. No agentloop Go code needs to change.

## Files to change

### 1. `example/loop/agentloop/acpx-config` — add a commented OpenRouter recipe

Append (do not replace the existing `agent: claude` example) commented blocks showing both routes:

```yaml
# --- Using OpenRouter instead of Anthropic directly -------------------------
# OpenRouter is wire-compatible with both the Anthropic and OpenAI APIs, so
# you can keep the `claude` agent (or switch to `codex`) and just redirect it
# via env vars set on the worker container. The API key is NOT placed in
# this file — agentloop never reads it; the agent CLI does.
#
# Route via Claude Code → OpenRouter (Anthropic-compatible path):
#   container env:
#     ANTHROPIC_BASE_URL=https://openrouter.ai/api/v1
#     ANTHROPIC_AUTH_TOKEN=<your-openrouter-key>      # NOT ANTHROPIC_API_KEY
#   agent: claude
#   promptArgs: [--model, anthropic/claude-3.7-sonnet]   # any OpenRouter slug
#
# Route via Codex → OpenRouter (OpenAI-compatible path):
#   container env:
#     OPENAI_BASE_URL=https://openrouter.ai/api/v1
#     OPENAI_API_KEY=<your-openrouter-key>
#   agent: codex
#   promptArgs: [--model, openai/gpt-4o]
```

### 2. `README.md` — new short subsection under the existing acpx-config discussion (~line 280)

Add a "Routing through OpenRouter" subsection that covers:

- **Why it works**: agentloop only invokes `acpx`; the API key is consumed by the underlying agent CLI's env, not by agentloop. So routing is purely an env-var question.
- **Local runs (`./run`)**: export `ANTHROPIC_BASE_URL` + `ANTHROPIC_AUTH_TOKEN` (or the `OPENAI_*` pair) in the shell that launches agentloop. Worker inherits the env.
- **Kubernetes runs**: put the key in a `Secret` and reference it from the worker Pod template via `envFrom` or explicit `env` entries. The dispatcher preserves the template's `env`/`envFrom` (`internal/k8s/dispatcher.go:457`, `:513`), so no agentloop change is needed. Show a 6-line YAML snippet:

  ```yaml
  envFrom:
    - secretRef: { name: openrouter }
  env:
    - { name: ANTHROPIC_BASE_URL, value: "https://openrouter.ai/api/v1" }
  ```

  with the `openrouter` Secret containing `ANTHROPIC_AUTH_TOKEN`.
- **Model selection**: `promptArgs: [--model, <openrouter-slug>]`. Link to https://openrouter.ai/models for the slug list. Call out that the slug must match the route (`anthropic/...` slugs for the `claude` agent's Anthropic path; `openai/...`, `meta-llama/...`, etc. for the `codex` agent's OpenAI path).
- **Caveat**: tool-use fidelity depends on the chosen model. Models that don't faithfully implement Anthropic-format tool use will break Claude Code's edit/bash tools. Recommend sticking to first-party Anthropic and OpenAI slugs unless the loop is read-only.
- **What this does NOT cover**: OpenRouter billing/quotas, OpenRouter-specific headers (`HTTP-Referer`, `X-Title`), and the `account:` label remains unchanged (still free-text — operators can set `account: openrouter` for clarity in posted comments).

### 3. `KUBERNETES.md` — one-paragraph cross-reference

Where the doc currently explains how to put a Claude/Anthropic key into the worker Pod, add a sibling paragraph: "To use OpenRouter, store the OpenRouter key in a Secret and inject `ANTHROPIC_AUTH_TOKEN` + `ANTHROPIC_BASE_URL` (or the OpenAI pair) on the worker container the same way. See `Routing through OpenRouter` in the README for the full env list."

## Non-goals

- No new field in `Config` (`internal/agent/agent.go`). The base URL / token belong in env, not in the loop config — they are credentials, not loop policy, and agentloop is intentionally agnostic to them.
- No new code paths in `internal/k8s/dispatcher.go`. The existing template-driven `env`/`envFrom` mechanism already carries arbitrary worker env without modification.
- No agent-CLI feature work. If a particular model's tool-use compatibility is poor, that is an acpx / Claude Code / Codex issue.

## Verification

1. Local: set the two env vars in the launching shell, run a single-issue loop end-to-end against a throwaway repo, confirm the run completes and `output.json` contains the expected JSON-RPC stream. Confirm via OpenRouter's activity dashboard that the request landed there.
2. Kubernetes: apply a `Secret` with the OpenRouter key, reference it in the worker `PodSpec` template, run one issue, `kubectl logs` the worker, confirm acpx prints the chosen model and that the run completes.
3. Model switching: change `promptArgs: [--model, ...]` to a different OpenRouter slug, re-run, confirm the new slug appears in OpenRouter activity.
