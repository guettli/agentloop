package main

import (
	"fmt"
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
}

// useModelProxy points the agent at the daemon's model proxy (#1585) when
// the dispatcher (or a -env Secret) set AGENTLOOP_MODEL_PROXY_URL. The agent
// then authenticates with the worker's Pod-bound RunStore token, which the
// proxy swaps for the real API key; the worker never holds that key. It
// reports whether the proxy is in use. The caller must then neither restore
// nor save the leader's subscription credential.
func useModelProxy(cfg *agent.Config, tokenFile string) (bool, error) {
	url := os.Getenv(k8s.ModelProxyURLEnv)
	if url == "" {
		return false, nil
	}
	for _, k := range modelProxyConflictEnv {
		if os.Getenv(k) != "" {
			return false, fmt.Errorf("%s is set, so the agent must use the model proxy, but %s is set too: remove %s from the agentloop-*-env Secrets", k8s.ModelProxyURLEnv, k, k)
		}
		if cfg != nil && cfg.Env[k] != "" {
			return false, fmt.Errorf("%s is set, so the agent must use the model proxy, but the acpx-config sets %s: remove it from the prompt's acpx-config", k8s.ModelProxyURLEnv, k)
		}
	}
	if cfg != nil && cfg.IsOpenRouter() {
		return false, fmt.Errorf("%s is set, so the agent must use the model proxy, but the acpx-config routes to OpenRouter: point the proxy at OpenRouter (--model-proxy-upstream) instead", k8s.ModelProxyURLEnv)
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
	if err := os.Setenv("ANTHROPIC_BASE_URL", url); err != nil {
		return false, err
	}
	if err := os.Setenv("ANTHROPIC_AUTH_TOKEN", token); err != nil {
		return false, err
	}
	return true, nil
}
