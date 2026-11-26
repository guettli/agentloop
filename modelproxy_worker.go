package main

import (
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/k8s"
)

// modelProxyConflictEnv are the variables that give the agent its own model
// credential or endpoint. With the model proxy on, any of them would bypass
// it, so the worker refuses to start instead of guessing which one wins.
var modelProxyConflictEnv = []string{
	"ANTHROPIC_BASE_URL",
	"ANTHROPIC_API_KEY",
	"ANTHROPIC_AUTH_TOKEN",
	"CLAUDE_CODE_OAUTH_TOKEN",
	// Claude Code ranks these provider switches above ANTHROPIC_AUTH_TOKEN.
	"CLAUDE_CODE_USE_BEDROCK",
	"CLAUDE_CODE_USE_VERTEX",
	"CLAUDE_CODE_USE_FOUNDRY",
}

// useModelProxy points the agent at the daemon's model proxy (#1585) when
// the dispatcher (or a -env Secret) set AGENTLOOP_MODEL_PROXY_URL. The agent
// then authenticates with the worker's Pod-bound RunStore token, which the
// proxy swaps for the real API key; the worker never holds that key. It
// reports whether the proxy is in use. The caller must then neither restore
// nor save the leader's subscription credential (nor the ~/.claude.json and
// ~/.claude/settings.json that ride along with it; a headless API-key run
// needs neither).
//
// Only claude can use the proxy, so any other agent in the acpx-config, also
// as a fallback, is refused: it would run on a provider key of its own.
//
// Known gap: a cloned repo's .claude/settings.json "env" block can still
// point Claude Code elsewhere. That sends the Pod token, not the key, so
// nothing leaks, but the proxy is bypassed.
func useModelProxy(cfg *agent.Config, tokenFile string) (bool, error) {
	raw := os.Getenv(k8s.ModelProxyURLEnv)
	if raw == "" {
		return false, nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false, fmt.Errorf("%s=%q must be an absolute http(s) URL", k8s.ModelProxyURLEnv, raw)
	}
	if cfg != nil && cfg.IsOpenRouter() {
		return false, fmt.Errorf("%s is set, so the agent must use the model proxy, but the acpx-config routes to OpenRouter: point the proxy at OpenRouter (--model-proxy-upstream) instead", k8s.ModelProxyURLEnv)
	}
	if cfg != nil {
		// The agents this run uses: Agents and Agent. Not AllAgents: a tool
		// override (e.g. a gemini review tool) is only used when the leader
		// applied it, and then it is already in Agents.
		for _, a := range append([]string{cfg.Agent}, cfg.Agents...) {
			if a != "" && a != "claude" {
				return false, fmt.Errorf("%s is set, so the agent must use the model proxy, but the acpx-config uses agent %q: only claude can use the proxy", k8s.ModelProxyURLEnv, a)
			}
		}
	}
	for _, k := range modelProxyConflictEnv {
		if os.Getenv(k) != "" {
			return false, fmt.Errorf("%s is set, so the agent must use the model proxy, but %s is set too in the worker environment (an agentloop-*-env Secret, the job template or devcontainer.json): remove it", k8s.ModelProxyURLEnv, k)
		}
		if cfg != nil && cfg.Env[k] != "" {
			return false, fmt.Errorf("%s is set, so the agent must use the model proxy, but the acpx-config sets %s: remove it from the prompt's acpx-config", k8s.ModelProxyURLEnv, k)
		}
	}
	data, err := os.ReadFile(tokenFile)
	if err != nil {
		return false, fmt.Errorf("model proxy: read the Pod-bound token: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return false, fmt.Errorf("model proxy: token file %s is empty", tokenFile)
	}
	// The agent child inherits these (agent.StartSpec.buildCmdEnv starts from
	// os.Environ). ANTHROPIC_AUTH_TOKEN goes out as "Authorization: Bearer".
	if err := os.Setenv("ANTHROPIC_BASE_URL", raw); err != nil {
		return false, err
	}
	if err := os.Setenv("ANTHROPIC_AUTH_TOKEN", token); err != nil {
		return false, err
	}
	return true, nil
}
